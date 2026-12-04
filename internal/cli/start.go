package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/container"
	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/kube"
	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/manifest"
)

type startOptions struct {
	maxSize, storageClass, image, listen, duration string
	nodeSelector                                   map[string]string
	deadline                                       time.Time
	openshift, kserve, maxSizeSet                  bool
}

// traceValuesFile and traceOnValues turn on the platform's request traces,
// as in the docs: the chart does not add the LMCache flag by itself.
const (
	traceValuesFile = "trace-values.yaml"
	traceOnValues   = `observability:
  enabled: true
  traces:
    requestTrace:
      enabled: true
engine:
  spec:
    extraArgs:
      - --enable-token-trace`
)

func newStart(o *options) *cobra.Command {
	s := &startOptions{}
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Deploy the trace collector and print the trace source settings",
		Long: `Deploys the trace collector, waits until it is ready, and prints the settings
that send request traces to it: for LMCache (with vLLM or SGLang), NVIDIA Dynamo,
KServe's payload logger with --kserve, and other routers. When run again, it keeps
the running collector's trace files and settings.

With the Tensormesh Platform, prints the settings and the helm command that turn
on its request traces instead: the platform release is never changed by tm-trace.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			size, err := resource.ParseQuantity(s.maxSize)
			if err != nil {
				return fmt.Errorf("--max-size: %w", err)
			}
			if _, err := manifest.Backups(size); err != nil {
				return fmt.Errorf("--max-size: %w", err)
			}
			s.maxSizeSet = cmd.Flags().Changed("max-size")
			if s.duration != "" {
				d, err := parseDuration(s.duration)
				if err != nil {
					return fmt.Errorf("--duration: %w", err)
				}
				s.deadline = time.Now().Add(d).Truncate(time.Second)
			}
			if o.useDocker() {
				if s.kserve {
					return errors.New("--kserve needs Kubernetes, where KServe runs")
				}
				return startDocker(cmd.Context(), o, s, size)
			}
			return startKube(cmd.Context(), o, s, size)
		},
	}
	f := cmd.Flags()
	f.StringVar(&s.maxSize, "max-size", manifest.DefaultSize, "most disk space for trace files: the volume size on Kubernetes; with --docker, start needs this much free space (minimum 5Gi)")
	f.StringVar(&s.storageClass, "storage-class", "", "StorageClass of the trace volume (default: the cluster's default)")
	f.StringToStringVar(&s.nodeSelector, "node-selector", nil, "run the collector on nodes with these labels, such as kubernetes.io/hostname=node-1")
	f.StringVar(&s.image, "collector-image", "", "collector image, for a mirror (default: the OpenTelemetry Collector Contrib image)")
	f.StringVar(&s.listen, "listen", "0.0.0.0", "host address for the collector ports, with --docker: 127.0.0.1 accepts traces from this host only")
	f.StringVar(&s.duration, "duration", "", "stop collecting after this time, such as 12h or 2d; the trace files stay for the analysis (default: until tm-trace stop)")
	f.BoolVar(&s.kserve, "kserve", false, "add an input for KServe's payload logger, and print the InferenceService logger setting")
	return cmd
}

func startKube(ctx context.Context, o *options, s *startOptions, size resource.Quantity) error {
	if o.dryRun && o.namespace != "" {
		return dryRunCollector(o, s, size, o.namespace)
	}
	c, err := kube.New(o.kubeconfig, o.context, o.out)
	if err != nil {
		return err
	}
	ns := o.namespace
	if ns == "" {
		ns = kitNamespace
		if r, err := c.FindRelease(ctx, kube.PlatformNamespace); err == nil && r != nil {
			return startPlatform(ctx, o, s, c, r)
		}
	} else if r, err := c.FindRelease(ctx, ns); err != nil {
		return err
	} else if r != nil {
		return startPlatform(ctx, o, s, c, r)
	}
	// A running collector keeps its settings when its objects are applied again.
	running, err := c.ExistingCollector(ctx, ns)
	if err != nil {
		return err
	}
	if running != nil {
		if !s.deadline.IsZero() {
			return fmt.Errorf("a trace collector already runs in namespace %s; --duration applies to a new one: run tm-trace stop first", ns)
		}
		if running.Size != nil {
			if s.maxSizeSet && running.Size.Cmp(size) != 0 {
				return fmt.Errorf("a trace collector with a %s volume already runs in namespace %s; --max-size applies to a new one: run tm-trace stop first", running.Size, ns)
			}
			size = *running.Size
		}
		s.deadline, s.kserve = running.Deadline, s.kserve || running.KServe
		if s.nodeSelector == nil {
			s.nodeSelector = running.NodeSelector
		}
		if s.image == "" && running.Image != defaultCollectorImage() {
			s.image = running.Image // a mirror from --collector-image
		}
	}
	if s.openshift, err = c.IsOpenShift(); err != nil {
		return err
	}
	if o.dryRun {
		return dryRunCollector(o, s, size, ns)
	}
	col, err := manifest.RenderCollector(collectorOptions(s, size, ns))
	if err != nil {
		return err
	}
	if err := c.EnsureNamespace(ctx, ns); err != nil {
		return err
	}
	if running != nil {
		o.say("A trace collector already runs in namespace %s: it keeps its trace files and settings.", ns)
	}
	for _, obj := range col.Objects() {
		if err := c.Apply(ctx, obj); err != nil {
			return err
		}
	}
	o.say("Waiting for the trace collector in namespace %s...", ns)
	if err := c.WaitDeployment(ctx, ns, kube.Collector, 5*time.Minute); err != nil {
		return err
	}
	o.say("The trace collector is ready. Its trace files stay under %s (--max-size).", size.String())
	sayDeadline(o, s.deadline)
	o.say("")
	printSourceSettings(o, fmt.Sprintf("http://%s.%s.svc:4317", kube.Collector, ns))
	if s.kserve {
		printKServeSettings(o, fmt.Sprintf("http://%s.%s.svc:%d%s", kube.Collector, ns, manifest.KServePort, manifest.KServePath))
	}
	printOtherSources(o, !s.kserve)
	o.say("\nAfter the collection period, run: tm-trace analyze%s", nsFlag(ns))
	return nil
}

func collectorOptions(s *startOptions, size resource.Quantity, ns string) manifest.CollectorOptions {
	return manifest.CollectorOptions{
		Namespace:    ns,
		Size:         size,
		StorageClass: s.storageClass,
		NodeSelector: s.nodeSelector,
		Image:        s.image,
		Deadline:     s.deadline,
		OpenShift:    s.openshift,
		KServe:       s.kserve,
	}
}

func dryRunCollector(o *options, s *startOptions, size resource.Quantity, ns string) error {
	col, err := manifest.RenderCollector(collectorOptions(s, size, ns))
	if err != nil {
		return err
	}
	nsObj := &corev1.Namespace{}
	nsObj.Name = ns
	return printYAML(o.out, append([]any{nsObj}, toAny(col.Objects())...)...)
}

func startPlatform(ctx context.Context, o *options, s *startOptions, c *kube.Client, r *kube.Release) error {
	o.say("Found the Tensormesh Platform: release %s, chart %s, namespace %s.", r.Name, r.Version, r.Namespace)
	if s.kserve {
		return errors.New("--kserve needs the trace collector of tm-trace: pass -n with a namespace for it")
	}
	if !s.deadline.IsZero() {
		return errors.New("--duration needs the trace collector of tm-trace; with the Tensormesh Platform, run tm-trace stop at the end of the collection window")
	}
	volume, err := c.RequestTraceVolume(ctx, r.Namespace)
	if err != nil {
		return err
	}
	engines, err := c.Engines(ctx, r.Namespace)
	if err != nil {
		return err
	}
	for _, e := range engines {
		if e.Old {
			o.say("Warning: engine %s runs %s. Request traces need LMCache 0.5.7 or later: set engine.spec.image.tag first.", e.Name, e.Image)
		}
	}
	missing := 0
	for _, e := range engines {
		if !e.TokenTrace {
			missing++
		}
	}
	if volume != "" && missing == 0 && len(engines) > 0 {
		o.say("Request traces are on. After the collection period, run: tm-trace analyze -n %s", r.Namespace)
		return nil
	}
	o.say("\nTo turn on request traces, save these settings as %s:\n\n%s\n", traceValuesFile, traceOnValues)
	o.say("If engine.spec.extraArgs is already set in the release, add %s to that list and keep the other flags.", kube.TokenTraceFlag)
	o.say("Then upgrade the release. The engine pods restart.\n\n  %s\n", kube.HelmCommand(r, traceValuesFile))
	o.say("After the collection period, run: tm-trace analyze -n %s", r.Namespace)
	return nil
}

func startDocker(ctx context.Context, o *options, s *startOptions, size resource.Quantity) error {
	rt, err := runtimeFor(ctx, o)
	if err != nil {
		return err
	}
	config, err := manifest.DockerConfig(size, s.deadline)
	if err != nil {
		return err
	}
	image := s.image
	if image == "" {
		col, err := manifest.RenderCollector(collectorOptions(s, size, kitNamespace))
		if err != nil {
			return err
		}
		image = col.Deployment.Spec.Template.Spec.Containers[0].Image
	}
	if err := rt.StartCollector(ctx, container.CollectorOptions{
		Dir: o.dir, Image: image, Listen: s.listen, Config: config, MaxSize: size.Value(), DryRun: o.dryRun,
	}); err != nil {
		return err
	}
	if o.dryRun {
		return nil
	}
	host, _ := os.Hostname()
	o.say("The trace collector is ready. Its trace files in %s stay under %s (--max-size).", traceDir(o.dir), size.String())
	sayDeadline(o, s.deadline)
	o.say("")
	printSourceSettings(o, fmt.Sprintf("http://%s:4317", host))
	printOtherSources(o, false)
	o.say("\nUse localhost instead of %s for sources on this host with host networking.", host)
	o.say("\nAfter the collection period, run: tm-trace analyze --docker%s", dirFlag(o.dir))
	return nil
}

func sayDeadline(o *options, deadline time.Time) {
	if !deadline.IsZero() {
		o.say("It stops collecting at %s (--duration). The trace files stay until tm-trace stop.", deadline.Format("2006-01-02 15:04 MST"))
	}
}

// parseDuration reads a Go duration, such as 90m or 12h, or a number of days,
// such as 2d.
func parseDuration(v string) (time.Duration, error) {
	var d time.Duration
	var err error
	if days, ok := strings.CutSuffix(v, "d"); ok {
		var n int
		n, err = strconv.Atoi(days)
		d = time.Duration(n) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(v)
	}
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not a positive duration, such as 90m, 12h or 2d", v)
	}
	return d, nil
}

func printKServeSettings(o *options, url string) {
	o.say(`
  KServe: add this logger to the predictor of each InferenceService, under
  spec.predictor:

    logger:
      mode: request
      url: %s`, url)
}

// defaultCollectorImage is the collector image when --collector-image is not set.
func defaultCollectorImage() string {
	col, err := manifest.RenderCollector(manifest.CollectorOptions{Size: resource.MustParse(manifest.DefaultSize)})
	if err != nil {
		return ""
	}
	return col.Deployment.Spec.Template.Spec.Containers[0].Image
}

// printOtherSources points to the sources that need more than the endpoint.
func printOtherSources(o *options, offerKServe bool) {
	if offerKServe {
		o.say(`
  KServe without LMCache: run tm-trace start --kserve to add an input for
  KServe's payload logger.`)
	}
	o.say(`
  Other routers: send their OpenTelemetry records to the same endpoint, and
  analyze them with tm-trace analyze --custom-format. See
  https://github.com/tensormesh-production/kv-cache-trace-analysis#custom-trace-formats`)
}

func printSourceSettings(o *options, endpoint string) {
	o.say(`Send traces to it:

  LMCache (vLLM or SGLang): add these flags to the lmcache server command, or to
  lmcache.mp.autostart.server_args when vLLM starts the server:

    --enable-token-trace --otlp-endpoint %[1]s

  NVIDIA Dynamo: set these environment variables on the frontend:

    DYN_REQUEST_TRACE=1
    DYN_REQUEST_TRACE_RECORDS=request_payload
    DYN_REQUEST_TRACE_SINKS=otel
    OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=%[1]s
    OTEL_BLRP_MAX_EXPORT_BATCH_SIZE=8`, endpoint)
}
