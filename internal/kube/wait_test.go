package kube

import (
	"bytes"
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/tensormesh-production/kv-cache-trace-analysis/internal/manifest"
)

// tm-trace start keeps the settings of a collector that already runs.
func TestExistingCollector(t *testing.T) {
	ctx := context.Background()
	if s, err := (&Client{K8s: fake.NewClientset()}).ExistingCollector(ctx, testNS); s != nil || err != nil {
		t.Errorf("no collector: %+v, %v", s, err)
	}
	deadline := time.Unix(1893456000, 0)
	col, err := manifest.RenderCollector(manifest.CollectorOptions{
		Namespace: testNS, Size: resource.MustParse("5Gi"), Deadline: deadline, KServe: true,
		NodeSelector: map[string]string{"kubernetes.io/hostname": "node-1"}, Image: "mirror.local/otel:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := (&Client{K8s: fake.NewClientset(col.Objects()...)}).ExistingCollector(ctx, testNS)
	if err != nil || s == nil || s.Size == nil || s.Size.String() != "5Gi" || !s.Deadline.Equal(deadline) || !s.KServe ||
		s.NodeSelector["kubernetes.io/hostname"] != "node-1" || s.Image != "mirror.local/otel:1" {
		t.Errorf("ExistingCollector = %+v, %v", s, err)
	}
}

// A pod that the API server refuses, for example over a quota, ends the wait
// with the reason instead of waiting until the timeout.
func TestRefusals(t *testing.T) {
	ctx := context.Background()
	defer func(g time.Duration) { refusalGrace = g }(refusalGrace)
	refusalGrace = 3 * time.Second
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: Collector, Namespace: testNS},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message: `pods "trace-collector-5b9c7d8f6-x2" is forbidden: exceeded quota: compute, requested: limits.cpu=2`,
		}}},
	}
	c := &Client{K8s: fake.NewClientset(d), Out: &bytes.Buffer{}}
	start := time.Now()
	err := c.WaitDeployment(ctx, testNS, Collector, time.Minute)
	if err == nil || err.Error() != "the trace-collector pod cannot be created: exceeded quota: compute, requested: limits.cpu=2" ||
		time.Since(start) < refusalGrace || time.Since(start) > refusalGrace+5*time.Second {
		t.Errorf("WaitDeployment = %v after %s", err, time.Since(start))
	}

	// A refusal that goes away, such as a quota that still counts a deleted pod, is only waited for.
	var since time.Time
	if lasting(&since, true) || lasting(&since, false) || !since.IsZero() {
		t.Errorf("lasting after the refusal went away: %v", since)
	}

	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "trace-analyzer-lmcache", Namespace: testNS, UID: "job-2"}}
	cs := fake.NewClientset()
	// The fake ignores field selectors: check the selector, and answer as the API would.
	cs.PrependReactor("list", "events", func(a ktesting.Action) (bool, runtime.Object, error) {
		sel := a.(ktesting.ListAction).GetListRestrictions().Fields
		list := &corev1.EventList{}
		for _, uid := range []string{"job-1", "job-2"} { // job-1: an earlier Job of the same name
			if sel.Matches(fields.Set{"involvedObject.uid": uid, "reason": "FailedCreate"}) {
				list.Items = append(list.Items, corev1.Event{
					Reason:  "FailedCreate",
					Message: `Error creating: pods "trace-analyzer-lmcache-x7k2p" is forbidden: exceeded quota: cpu (` + uid + `)`,
				})
			}
		}
		return true, list, nil
	})
	c = &Client{K8s: cs}
	if reason, ok := c.createRefusal(ctx, job); !ok || reason != "exceeded quota: cpu (job-2)" {
		t.Errorf("createRefusal = %q, %v", reason, ok)
	}
	job.UID = "job-3"
	if reason, ok := c.createRefusal(ctx, job); ok {
		t.Errorf("createRefusal without events = %q", reason)
	}
}

// While its volume is created, the collector pod waits with a plain message.
func TestPodProblemVolume(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trace-collector-1", Namespace: testNS, Labels: map[string]string{"app.kubernetes.io/name": Collector}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
			Message: "0/3 nodes are available: pod has unbound immediate PersistentVolumeClaims. not found",
		}}},
	}
	c := &Client{K8s: fake.NewClientset(pod)}
	got := c.podProblem(context.Background(), testNS, "app.kubernetes.io/name="+Collector)
	if got != "pod trace-collector-1 is waiting for its volume to be created" {
		t.Errorf("podProblem = %q", got)
	}
}
