// Package diagnosis explains a snapshot using only the evidence it carries.
// It performs no network calls or mutations. It also works on older snapshots.
package diagnosis

import (
	"fmt"
	"time"

	"capscope/internal/store"
)

type Fact struct {
	Source string `json:"source"`
	Detail string `json:"detail"`
}

// Check retains the dashboard advice contract. Recommendations never execute
// commands or interpolate untrusted labels and log text into shell snippets.
type Check struct {
	Category string `json:"category"`
	Severity string `json:"severity"`
	Action   string `json:"action"`
	Detail   string `json:"detail"`
}

type Report struct {
	Code       string  `json:"code"`
	Confidence string  `json:"confidence"` // observed, inferred or unknown
	Conclusion string  `json:"conclusion"`
	Evidence   []Fact  `json:"evidence"`
	Checks     []Check `json:"checks"`
}

func (r *Report) fact(source, detail string) {
	r.Evidence = append(r.Evidence, Fact{Source: source, Detail: detail})
}

func (r *Report) check(category, severity, action, detail string) {
	r.Checks = append(r.Checks, Check{Category: category, Severity: severity, Action: action, Detail: detail})
}

// Classify prioritizes recorded runtime observations over exit conventions.
// A signal event shows that a signal was sent. It cannot identify the sender.
func Classify(sn store.Snapshot) Report {
	var r Report
	if sn.Kind != "unhealthy" {
		r.fact("exit", fmt.Sprintf("Process exit code %d.", sn.ExitCode))
	}
	switch {
	case sn.OOMKilled:
		r.Code, r.Confidence = "oom", "observed"
		r.Conclusion = "The runtime recorded an out-of-memory (OOM) kill."
		r.fact("runtime", "The snapshot has an OOM event or a positive runtime OOM flag.")
		r.check("memory", "high", "Check the memory budget", "Compare the limit, sampled usage and host memory pressure. Check for a workload spike or sustained growth before changing limits.")
	case sn.Kind == "unhealthy":
		r.Code, r.Confidence = "unhealthy", "observed"
		r.Conclusion = "The runtime reported a failed health check while the container was running."
		r.fact("health", "The snapshot was triggered by an unhealthy transition.")
		r.check("health", "medium", "Inspect the health check", "Review probe output, timing and dependencies while the container is still running.")
	case sn.Kubernetes != nil && sn.Kubernetes.Signal > 0:
		r.Code, r.Confidence = "signal", "observed"
		r.Conclusion = fmt.Sprintf("Kubernetes reported termination by signal %d. The initiator is unknown.", sn.Kubernetes.Signal)
		r.check("ops", "medium", "Review pod events", "Compare probe failures, eviction and rollout timing with the termination.")
	case sn.Kind == "killed":
		r.Code, r.Confidence = "signal", "observed"
		r.Conclusion = fmt.Sprintf("The runtime recorded a signal before exit %d. The initiator is unknown.", sn.ExitCode)
		r.fact("runtime", "The collector observed a nonzero signal before the exit.")
		r.check("ops", "medium", "Check signal timing", "Compare the signal with deploy history, manual stops and the shutdown grace period.")
	case sn.ExitCode == 0:
		r.Code, r.Confidence = "clean_exit", "observed"
		r.Conclusion = "The process returned exit code 0."
		r.check("ops", "low", "Confirm expected completion", "Check whether this workload is a one-shot job or a long-running service.")
	case sn.ExitCode == 137:
		r.Code, r.Confidence = "exit_137", "unknown"
		r.Conclusion = "Exit 137 is consistent with SIGKILL. The snapshot does not establish the cause."
		r.fact("runtime", "No positive runtime OOM flag or explicit signal was captured for this exit.")
		r.check("ops", "medium", "Confirm what stopped the process", "Check the recorded lifecycle, host OOM messages and shutdown timeouts before changing memory limits.")
	case sn.ExitCode == 143:
		r.Code, r.Confidence = "possible_sigterm", "inferred"
		r.Conclusion = "Exit 143 is consistent with SIGTERM. The source of the stop is unconfirmed."
		r.check("ops", "low", "Check shutdown handling", "Review stop requests and the time allowed for a graceful shutdown.")
	case sn.ExitCode == 139:
		r.Code, r.Confidence = "possible_segfault", "inferred"
		r.Conclusion = "Exit 139 is consistent with a segmentation fault."
		r.check("code", "high", "Look for a crash dump", "Check runtime errors, stack traces and native library changes.")
	case sn.ExitCode == 126 || sn.ExitCode == 127:
		r.Code, r.Confidence = "command", "inferred"
		r.Conclusion = fmt.Sprintf("Exit %d can indicate that the command was missing or could not execute.", sn.ExitCode)
		r.check("config", "high", "Check the startup command", "Verify the entrypoint, command path, interpreter and executable permissions in this image.")
	default:
		r.Code, r.Confidence = "nonzero_exit", "unknown"
		r.Conclusion = fmt.Sprintf("The process exited with code %d. Its cause is unknown.", sn.ExitCode)
		r.check("code", "medium", "Check application errors", "Compare the final log lines with the application's documented exit codes.")
	}
	return r
}

// Analyze adds observations without upgrading temporal correlations to causes.
func Analyze(sn store.Snapshot) Report {
	r := Classify(sn)
	if pod := sn.Kubernetes; pod != nil {
		r.fact("kubernetes", fmt.Sprintf("Pod %s/%s, container %s. Termination reason %s. Restart count %d.",
			pod.Namespace, pod.Pod, pod.Container, pod.Reason, sn.RestartCount))
		if pod.BackOff {
			if pod.BackOffSource == "event" {
				r.fact("kubernetes", "Kubernetes emitted a BackOff warning for failed container restarts (CrashLoopBackOff).")
			} else {
				r.fact("kubernetes", "Kubernetes reported CrashLoopBackOff in the container waiting state.")
			}
			r.check("restart", "high", "Inspect the previous execution", "Compare its final logs with the next startup and check the pod restart policy and probes.")
		}
		if pod.Signal > 0 {
			r.fact("signal", fmt.Sprintf("Kubernetes reported termination signal %d.", pod.Signal))
		}
		if !pod.LogsRead {
			r.fact("logs", "The Kubernetes log tail was unavailable. Any displayed lines were collected earlier.")
		}
	}
	var peak int64
	for _, p := range sn.Metrics {
		peak = max(peak, p.Mem)
	}
	if len(sn.Metrics) > 0 {
		detail := fmt.Sprintf("Peak sampled memory was %.1f MiB across %d samples.", float64(peak)/(1<<20), len(sn.Metrics))
		if sn.MemLimit > 0 {
			detail += fmt.Sprintf(" Recorded limit %.1f MiB.", float64(sn.MemLimit)/(1<<20))
		}
		r.fact("metrics", detail)
	}
	errors := 0
	for _, row := range sn.Logs {
		switch row.Level {
		case "error", "fatal", "err":
			errors++
		}
	}
	if errors > 0 {
		r.fact("logs", fmt.Sprintf("%d of %d captured log lines were marked as errors.", errors, len(sn.Logs)))
	}
	if sn.RestartsWindow >= 2 {
		r.fact("restarts", fmt.Sprintf("%d deaths in the recorded restart window.", sn.RestartsWindow))
		r.check("restart", "high", "Review repeated exits", "Compare consecutive failures and restart policy before increasing the retry count.")
	}
	if d := sn.Deploy; d != nil && d.App == sn.App && d.TS > 0 && d.TS <= sn.TS {
		gap := sn.TS - d.TS
		if gap <= (15 * time.Minute).Milliseconds() {
			r.fact("deploy", fmt.Sprintf("An app deploy marker preceded the snapshot by %d seconds. Timing alone cannot establish causation.", gap/1000))
			r.check("deploy", "medium", "Compare releases", "Check whether failures started on the new version and whether other replicas were affected.")
		}
	}
	return r
}
