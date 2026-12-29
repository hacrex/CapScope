package collector

import (
	"testing"

	"capscope/internal/config"
)

func TestPodmanLogBoundary(t *testing.T) {
	var pos, replay logPosition
	for range 3 {
		if !pos.accept(100, &replay, true) {
			t.Fatal("dropped a distinct line at the same timestamp")
		}
	}
	replay = pos
	for range 3 {
		if pos.accept(100, &replay, true) {
			t.Fatal("accepted a replayed line")
		}
	}
	if !pos.accept(100, &replay, true) || !pos.accept(101, &replay, true) || pos.accept(100, &replay, true) {
		t.Fatal("incorrect cursor after reconnect")
	}
	if pos.accept(101, &replay, false) {
		t.Fatal("changed the existing Docker deduplication rule")
	}
	d := &Manager{}
	p := &Manager{cfg: config.Config{Runtime: "podman"}}
	if d.cursorKey() != "event_cursor_ns" || d.cursorKey() == p.cursorKey() {
		t.Fatal("Docker and Podman must not share the event replay cursor")
	}
}
