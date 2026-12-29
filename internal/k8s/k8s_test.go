package k8s

import (
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewTLSServer(h)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	opts := Options{
		Endpoint: server.URL, Namespace: "ops", Selector: "app in (api,shop)",
		CAFile: filepath.Join(dir, "ca.crt"), TokenFile: filepath.Join(dir, "token"),
	}
	if err := os.WriteFile(opts.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(opts.TokenFile, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNamespaceAndTLS(t *testing.T) {
	for _, o := range []Options{
		{Namespace: "", Endpoint: "https://cluster"},
		{Namespace: "../default", Endpoint: "https://cluster"},
		{Namespace: "ops", Endpoint: "http://cluster"},
		{Namespace: "ops", Endpoint: "https://user@cluster"},
		{Namespace: "ops", Endpoint: "https://cluster/other"},
	} {
		if o.Validate() == nil {
			t.Errorf("accepted invalid settings: %+v", o)
		}
	}
}

func TestTokenRotationPaginationAndRedirect(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/api/v1/namespaces/ops/pods" || q.Get("labelSelector") != "app in (api,shop)" {
			t.Errorf("unexpected request %s", r.URL)
		}
		want := "Bearer initial"
		if n >= 3 {
			want = "Bearer rotated"
		}
		if r.Header.Get("Authorization") != want {
			t.Error("stale or missing service account token")
		}
		switch n {
		case 1:
			_, _ = fmt.Fprint(w, `{"metadata":{"continue":"page&two"},"items":[{"metadata":{"namespace":"ops","name":"shop","uid":"a1"}}]}`)
		case 2:
			if q.Get("continue") != "page&two" {
				t.Error("lost continuation token")
			}
			_, _ = fmt.Fprint(w, `{"items":[] }`)
		case 3:
			http.Redirect(w, r, "/untrusted", http.StatusFound)
		case 4:
			_, _ = fmt.Fprint(w, `{"items":[{"metadata":{"namespace":"other","name":"api","uid":"a2"}}]}`)
		default:
			t.Error("unexpected additional request")
		}
	})
	pods, err := c.ListPods(t.Context())
	if err != nil || len(pods) != 1 || calls.Load() != 2 {
		t.Fatalf("pods %v, err %v", pods, err)
	}
	if err := os.WriteFile(c.opts.TokenFile, []byte("rotated\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListPods(t.Context()); !errors.Is(err, StatusError(http.StatusFound)) {
		t.Fatalf("followed a redirect: %v", err)
	}
	if _, err := c.ListPods(t.Context()); err == nil {
		t.Fatal("accepted cross-namespace data")
	}
}

func TestRejectPodReplacement(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/namespaces/ops/pods/shop/log":
			if r.URL.Query().Get("previous") != "true" {
				t.Error("missing previous flag")
			}
			_, _ = fmt.Fprint(w, "2026-01-01T01:02:03Z replacement log\n")
		case "/api/v1/namespaces/ops/pods/shop":
			_, _ = fmt.Fprint(w, `{"metadata":{"namespace":"ops","name":"shop","uid":"new"}}`)
		default:
			t.Error("unexpected URL")
		}
	})
	p := Pod{Metadata: Metadata{Namespace: "ops", Name: "shop", UID: "old"}}
	if lines, err := c.Logs(t.Context(), p, Container{Name: "api"}, true, 10, 1024); !errors.Is(err, ErrChanged) || len(lines) != 0 {
		t.Fatal("attributed a replacement pod's logs to the old UID")
	}
}

func TestPodMetricsVersionAndUnits(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apis/metrics.k8s.io/v1/namespaces/ops/pods/shop":
			w.WriteHeader(http.StatusNotFound)
		case "/apis/metrics.k8s.io/v1beta1/namespaces/ops/pods/shop":
			_, _ = fmt.Fprint(w, `{"metadata":{"namespace":"ops","name":"shop"},"timestamp":"2026-01-01T12:13:14Z",
"containers":[{"name":"api","usage":{"cpu":"250m","memory":"32Mi"}},
{"name":"bad","usage":{"cpu":"err","memory":"1Gi"}}]}`)
		default:
			t.Error("unexpected metrics URL")
		}
	})
	metrics, err := c.Metrics(t.Context(), Pod{Metadata: Metadata{Name: "shop", Namespace: "ops", UID: "a1"}})
	if err != nil || len(metrics) != 1 || metrics["api"].CPU != 25 || metrics["api"].Memory != 32<<20 ||
		!metrics["api"].Time.Equal(time.Date(2026, 1, 1, 12, 13, 14, 0, time.UTC)) {
		t.Fatalf("samples %+v, error %v", metrics, err)
	}
}

func TestBackOffEvents(t *testing.T) {
	p := Pod{Metadata: Metadata{Name: "shop", Namespace: "ops", UID: "a1"}}
	p.Status.ContainerStatuses = []Container{{Name: "worker"}, {Name: "sidecar"}}
	p.Status.InitContainerStatuses = []Container{{Name: "init"}}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/api/v1/namespaces/ops/events" ||
			q.Get("fieldSelector") != "involvedObject.kind=Pod,involvedObject.uid=a1,reason=BackOff,type=Warning" ||
			q.Get("limit") != "100" {
			t.Errorf("unexpected event request %s", r.URL)
		}
		_, _ = fmt.Fprint(w, `{"items":[
{"type":"Warning","reason":"BackOff","message":"Back-off restarting failed container worker in pod shop",
"involvedObject":{"kind":"Pod","uid":"a1","namespace":"ops","name":"shop","fieldPath":"spec.containers{worker}"},
"eventTime":"2026-01-02T10:00:05Z","series":{"lastObservedTime":"2026-01-02T10:00:07Z"}},
{"type":"Warning","reason":"BackOff","message":"Back-off restarting failed container init in pod shop",
"involvedObject":{"kind":"Pod","uid":"a1","namespace":"ops","name":"shop","fieldPath":"spec.initContainers{init}"},
"lastTimestamp":"2026-01-02T10:00:02Z"},
{"type":"Warning","reason":"BackOff","message":"Back-off pulling image for sidecar",
"involvedObject":{"kind":"Pod","uid":"a1","namespace":"ops","name":"shop","fieldPath":"spec.containers{sidecar}"},
"lastTimestamp":"2026-01-02T10:00:08Z"},
{"type":"Warning","reason":"BackOff","message":"Back-off restarting failed container worker in pod shop",
"involvedObject":{"kind":"Pod","uid":"a2","namespace":"ops","name":"shop","fieldPath":"spec.containers{worker}"},
"lastTimestamp":"2026-01-02T10:00:09Z"},
{"type":"Warning","reason":"BackOff","message":"Back-off restarting failed container worker in pod shop",
"involvedObject":{"kind":"Pod","uid":"a1","namespace":"ops","name":"shop","fieldPath":"spec.containers{sidecar}"},
"lastTimestamp":"2026-01-02T10:00:11Z"}]}`)
	})
	got, err := c.BackOffs(t.Context(), p)
	if err != nil || len(got) != 2 || got["worker"].Format(time.RFC3339) != "2026-01-02T10:00:07Z" ||
		got["init"].Format(time.RFC3339) != "2026-01-02T10:00:02Z" {
		t.Fatalf("incorrect restart evidence: %v %v", got, err)
	}
}
