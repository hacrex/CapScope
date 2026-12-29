package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"time"
)

type Sample struct {
	Time   time.Time
	CPU    float64 // percent of one core
	Memory int64   // bytes
}

var quantity = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([a-zA-Z]*)$`)

func amount(s string, units map[string]float64) (float64, bool) {
	match := quantity.FindStringSubmatch(s)
	if match == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(match[1], 64)
	factor, ok := units[match[2]]
	value := n * factor
	return value, ok && err == nil && value < math.MaxInt64
}

var (
	cpuUnits = map[string]float64{"": 100, "m": 0.1, "u": 0.0001, "n": 0.0000001}
	memUnits = map[string]float64{
		"": 1, "Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40,
		"k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12,
	}
)

// Metrics is opt-in. Only the selected pod is requested. Keep a missing or
// unsupported reading absent instead of storing a misleading zero sample.
func (c *Client) Metrics(ctx context.Context, p Pod) (map[string]Sample, error) {
	if !c.validPod(p) {
		return nil, errors.New("invalid pod identity")
	}
	get := func(version string) ([]byte, error) {
		path := "/apis/metrics.k8s.io/" + version + "/namespaces/" + c.opts.Namespace + "/pods/" + p.Metadata.Name
		return c.get(ctx, path, nil, 1<<20)
	}
	b, err := get("v1")
	if errors.Is(err, StatusError(404)) {
		b, err = get("v1beta1")
	}
	if err != nil {
		return nil, err
	}
	var data struct {
		Metadata   Metadata
		Timestamp  time.Time
		Containers []struct {
			Name  string
			Usage struct{ CPU, Memory string }
		}
	}
	if json.Unmarshal(b, &data) != nil || data.Timestamp.IsZero() ||
		data.Metadata.Namespace != p.Metadata.Namespace || data.Metadata.Name != p.Metadata.Name ||
		(data.Metadata.UID != "" && data.Metadata.UID != p.Metadata.UID) {
		return nil, errors.New("invalid pod metrics")
	}
	out := make(map[string]Sample)
	for _, item := range data.Containers {
		cpu, okCPU := amount(item.Usage.CPU, cpuUnits)
		mem, okMem := amount(item.Usage.Memory, memUnits)
		if okCPU && okMem {
			out[item.Name] = Sample{Time: data.Timestamp, CPU: cpu, Memory: int64(mem)}
		}
	}
	return out, nil
}
