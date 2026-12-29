package docker

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// This restricts CapScope's requests. The socket itself still grants all
// permissions of its owner and must be protected by the operator.
type readOnlyTransport struct{ next http.RoundTripper }

func (t readOnlyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errors.New("podman collection is read-only")
	}
	return t.next.RoundTrip(r)
}

func (c *Client) since(t time.Time) string {
	if c.podman {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

func normalizePodman(e *Event, health string) {
	if e.Type != "container" {
		return
	}
	if e.Actor.Attributes == nil {
		e.Actor.Attributes = make(map[string]string)
	}
	a := e.Actor.Attributes
	switch e.Action {
	case "remove":
		e.Action = "destroy"
	case "die", "died":
		e.Action = "die"
		if a["exitCode"] == "" {
			a["exitCode"] = a["containerExitCode"]
		}
	case "health_status", "health_status_changed":
		e.Action = "health_status"
		if health != "" {
			a["status"] = health
		}
	}
}
