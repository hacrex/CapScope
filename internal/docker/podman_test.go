package docker

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPodmanStream(t *testing.T) {
	from := time.Unix(1700000000, 123).UTC()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" || r.URL.Query().Get("since") != from.Format(time.RFC3339Nano) {
			t.Errorf("unexpected request: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"Type":"container","Action":"died","Actor":{"ID":"a","Attributes":{"containerExitCode":"42"}},"timeNano":1234}
{"Type":"container","Action":"die","Actor":{"ID":"b","Attributes":{"exitCode":"0","containerExitCode":"1"}}}
{"Type":"container","Action":"health_status","HealthStatus":"unhealthy","Actor":{"ID":"b"}}
{"Type":"container","Action":"remove","Actor":{"ID":"b"}}
{"Type":"image","Action":"remove"}
`))
	}))
	defer s.Close()
	c, err := New("tcp://" + strings.TrimPrefix(s.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	c.podman = true
	var events []Event
	err = c.Events(t.Context(), from, func(e Event) error {
		events = append(events, e)
		return nil
	})
	if err != nil || len(events) != 5 || events[0].TimeNano != 1234 || events[0].Action != "die" ||
		events[0].Actor.Attributes["exitCode"] != "42" || events[1].Actor.Attributes["exitCode"] != "0" ||
		events[2].Actor.Attributes["status"] != "unhealthy" || events[3].Action != "destroy" || events[4].Action != "remove" {
		t.Fatalf("unexpected events: %+v, %v", events, err)
	}
}

func TestPodmanClientRejectsWrites(t *testing.T) {
	if _, err := NewForRuntime("tcp://localhost:2375", "podman"); err == nil {
		t.Fatal("accepted TCP for Podman")
	}
	c, err := NewForRuntime("unix:///unused.sock", "podman")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StartContainer(t.Context(), "example"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected rejection before dialing: %v", err)
	}
}
