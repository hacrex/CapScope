package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// BackOffs is opt-in because listing Events requires an additional RBAC verb.
// The kubelet can emit a restart warning before status reports a waiting
// state. A generic BackOff can also mean an image pull failure. Require the
// specific restart warning, object identity, container and occurrence time.
func (c *Client) BackOffs(ctx context.Context, p Pod) (map[string]time.Time, error) {
	if !c.validPod(p) {
		return nil, errors.New("invalid pod identity")
	}
	selector := "involvedObject.kind=Pod,involvedObject.uid=" + p.Metadata.UID + ",reason=BackOff,type=Warning"
	b, err := c.get(ctx, "/api/v1/namespaces/"+c.opts.Namespace+"/events",
		url.Values{"fieldSelector": {selector}, "limit": {"100"}}, 2<<20)
	if err != nil {
		return nil, err
	}
	var data struct {
		Items []struct {
			InvolvedObject           struct{ Kind, UID, Namespace, Name, FieldPath string }
			Type, Reason, Message    string
			EventTime, LastTimestamp time.Time
			Series                   struct{ LastObservedTime time.Time }
		}
	}
	if json.Unmarshal(b, &data) != nil || data.Items == nil {
		return nil, errors.New("invalid pod events")
	}
	out := make(map[string]time.Time)
	containers := p.Containers()
	for _, event := range data.Items {
		ref := event.InvolvedObject
		if event.Type != "Warning" || event.Reason != "BackOff" || ref.Kind != "Pod" ||
			ref.Namespace != c.opts.Namespace || ref.Name != p.Metadata.Name || ref.UID != p.Metadata.UID {
			continue
		}
		ts := event.LastTimestamp
		if event.EventTime.After(ts) {
			ts = event.EventTime
		}
		if event.Series.LastObservedTime.After(ts) {
			ts = event.Series.LastObservedTime
		}
		for _, ctr := range containers {
			if ref.FieldPath != "spec.containers{"+ctr.Name+"}" && ref.FieldPath != "spec.initContainers{"+ctr.Name+"}" {
				continue
			}
			if strings.HasPrefix(event.Message, "Back-off restarting failed container "+ctr.Name+" ") && ts.After(out[ctr.Name]) {
				out[ctr.Name] = ts
			}
		}
	}
	return out, nil
}
