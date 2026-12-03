package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/kube"
	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/manifest"
)

func newStatus(o *options) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show how much the trace collector has collected so far",
		Long: `Shows the state of the trace collector and how much it has collected: the
number of request records on Kubernetes, read from the collector's metrics, or
the size of the trace files with --docker. It changes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.useDocker() {
				return statusDocker(cmd.Context(), o)
			}
			return statusKube(cmd.Context(), o)
		},
	}
}

func statusKube(ctx context.Context, o *options) error {
	c, err := kube.New(o.kubeconfig, o.context, o.out)
	if err != nil {
		return err
	}
	t, err := findTarget(ctx, o, c)
	if err != nil {
		return err
	}
	s, err := c.CollectorStatus(ctx, t)
	if err != nil {
		return err
	}
	name := "Trace collector"
	if t.Kind == kube.Platform {
		name = "Tensormesh Platform collector"
	}
	if s.Pod == "" {
		o.say("%s in namespace %s: no collector pod.", name, t.Namespace)
	} else {
		o.say("%s in namespace %s: pod %s on node %s, %s%s.", name, t.Namespace, s.Pod, s.Node, s.Phase, since(s.Started))
	}
	if s.Counts != nil {
		logs := "NVIDIA Dynamo"
		if s.KServe {
			logs = "NVIDIA Dynamo and KServe"
		}
		o.say("Request records written since the collector started: %s spans (LMCache) and %s log records (%s).",
			count(s.Counts.Spans), count(s.Counts.LogRecords), logs)
		if s.Counts.AfterDeadline > 0 {
			o.say("Records dropped after the --duration deadline: %s.", count(s.Counts.AfterDeadline))
		}
		if s.Counts.Spans == 0 && s.Counts.LogRecords == 0 {
			sayNoRecords(o, s.KServe, s.Deadline)
		}
	} else {
		o.say("Request records: not available (%v).", s.CountsError)
	}
	if t.Kind == kube.Kit {
		endpoint := fmt.Sprintf("http://%s.%s.svc", kube.Collector, t.Namespace)
		if s.KServe {
			o.say("Send traces to %s:4317, and KServe's logger to %s:%d%s.", endpoint, endpoint, manifest.KServePort, manifest.KServePath)
		} else {
			o.say("Send traces to %s:4317.", endpoint)
		}
	}
	if s.VolumeSize != "" {
		o.say("Trace volume: %s, %s.", t.Volume, s.VolumeSize)
	}
	sayCollectionEnd(o, s.Deadline)
	o.say("For the report, run: tm-trace analyze%s", nsFlag(t.Namespace))
	return nil
}

func statusDocker(ctx context.Context, o *options) error {
	rt, err := runtimeFor(ctx, o)
	if err != nil {
		return err
	}
	s, err := rt.CollectorStatus(ctx, o.dir)
	if err != nil {
		return err
	}
	if s.State == "" {
		o.say("Trace collector: no %s container.", rt.Bin)
	} else {
		o.say("Trace collector (%s): %s%s.", rt.Bin, s.State, since(s.Started))
	}
	if s.Files == 0 {
		o.say("Trace files in %s: none yet.", traceDir(o.dir))
		if s.State != "" {
			sayNoRecords(o, false, s.Deadline)
		}
	} else {
		files := "files"
		if s.Files == 1 {
			files = "file"
		}
		o.say("Trace files in %s: %s in %d %s, newest written %s.", traceDir(o.dir), size(s.Bytes), s.Files, files, s.Newest.Format("2006-01-02 15:04 MST"))
	}
	if s.State != "" {
		host, _ := os.Hostname()
		o.say("Send traces to http://%s:4317.", host)
	}
	sayCollectionEnd(o, s.Deadline)
	o.say("For the report, run: tm-trace analyze --docker%s", dirFlag(o.dir))
	return nil
}

// sayNoRecords says what to check when the collector has no records yet,
// unless its --duration deadline has passed.
func sayNoRecords(o *options, kserve bool, deadline time.Time) {
	if !deadline.IsZero() && time.Now().After(deadline) {
		return
	}
	port := "port 4317"
	if kserve {
		port = "port 4317, or 8088 for KServe"
	}
	o.say("No request records yet: check that the trace sources use the settings from tm-trace start, and can reach the collector (%s).", port)
}

func sayCollectionEnd(o *options, deadline time.Time) {
	switch {
	case deadline.IsZero():
	case time.Now().After(deadline):
		o.say("Collection stopped at %s (--duration).", deadline.Format("2006-01-02 15:04 MST"))
	default:
		o.say("Collection stops at %s (--duration).", deadline.Format("2006-01-02 15:04 MST"))
	}
}

func since(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return " since " + t.Local().Format("2006-01-02 15:04 MST")
}

// size formats bytes in MiB below 1 GiB, else in GiB.
func size(b int64) string {
	if b < 1<<30 {
		return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
	}
	return gib(b)
}

func count(v float64) string {
	return fmt.Sprintf("%.0f", v)
}
