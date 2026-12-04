package kube

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
)

func TestParseCounts(t *testing.T) {
	text := `# HELP otelcol_exporter_sent_spans Number of spans successfully sent to destination.
# TYPE otelcol_exporter_sent_spans counter
otelcol_exporter_sent_log_records{exporter="file/request-trace"} 300
otelcol_exporter_sent_spans{exporter="file/request-trace"} 280
otelcol_exporter_sent_spans_total{exporter="file/request-trace",service_name="otelcol-contrib"} 20
otelcol_exporter_sent_spans{exporter="otlp/tempo"} 999
otelcol_processor_filter_logs_filtered{filter="filter/deadline"} 4
otelcol_processor_filter_spans_filtered{filter="filter/deadline"} 6
otelcol_processor_filter_spans_filtered{filter="filter/request-trace"} 50
otelcol_process_uptime 7.48
`
	c := ParseCounts(text)
	if c.Spans != 300 || c.LogRecords != 300 || c.AfterDeadline != 10 {
		t.Errorf("ParseCounts = %+v", c)
	}
	if c := ParseCounts(""); c.Spans != 0 || c.LogRecords != 0 {
		t.Errorf("empty: %+v", c)
	}
}

// An API server or proxy that refuses the WebSocket upgrade makes status port
// forward over SPDY.
func TestTrySPDY(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL + "/api/v1/namespaces/ns/pods/p/portforward")
	if err != nil {
		t.Fatal(err)
	}
	d, err := portforward.NewSPDYOverWebsocketDialer(u, &rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.Dial(portforward.PortForwardProtocolV1Name); err == nil || !trySPDY(err) {
		t.Errorf("trySPDY(%v) = false", err)
	}
	if trySPDY(errors.New("connection refused")) {
		t.Error("trySPDY: want false for other errors")
	}
}
