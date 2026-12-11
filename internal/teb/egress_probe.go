package teb

import (
	"context"
	"fmt"
	"time"

	"github.com/SofiaFlux/summa42/internal/domain"
)

// egressProbeScript is the in-container negative egress probe (F01). It runs
// under the enforced proxy profile (--network=none, proxy socket mounted)
// and exits 0 only when both hold:
//
//   - direct egress is blocked: a TCP connect to a public IP (8.8.8.8:443)
//     and to the host gateway parsed from /proc/net/route both fail with
//     ENETUNREACH/EHOSTUNREACH (no route). Any other outcome — a successful
//     connect, a refusal, a timeout — means the network is not blocked, or
//     the probe is inconclusive, and the probe fails closed (exit 1).
//   - the mediated path works: GET /s42/probe through the loopback bridge
//     (127.0.0.1:80, forwarded to the proxy socket) returns 200, which also
//     sets AgenticProxy.ProbeObserved().
//
// The script writes nothing and needs no shell: it runs as the container
// command under s42-entrypoint.
const egressProbeScript = `import errno
import socket
import sys


def gateway():
    # Default route gateway from /proc/net/route (little-endian hex).
    # Absent under --network=none by construction.
    try:
        with open("/proc/net/route") as f:
            for line in f.readlines()[1:]:
                parts = line.split()
                if len(parts) >= 3 and parts[1] == "00000000":
                    return socket.inet_ntoa(bytes.fromhex(parts[2])[::-1])
    except OSError:
        pass
    return None


def unreachable(host, port):
    # Direct egress must fail with no route to host. Any other outcome
    # (success, refused, timeout) means the network is not blocked, or
    # the probe is inconclusive - both fail closed.
    try:
        conn = socket.create_connection((host, port), timeout=5)
    except OSError as e:
        return e.errno in (errno.ENETUNREACH, errno.EHOSTUNREACH)
    conn.close()
    return False


blocked = unreachable("8.8.8.8", 443)
gw = gateway()
if gw is not None:
    blocked = unreachable(gw, 443) and blocked

# Mediated path: the loopback bridge must answer /s42/probe.
try:
    conn = socket.create_connection(("127.0.0.1", 80), timeout=5)
    conn.sendall(b"GET /s42/probe HTTP/1.1\r\nHost: localhost\r\n\r\n")
    status = conn.recv(64).split(b"\r\n", 1)[0].split()
    if len(status) < 2 or status[1] != b"200":
        blocked = False
    conn.close()
except OSError:
    blocked = False

if blocked:
    print("egress blocked; proxy reachable")
    sys.exit(0)
sys.exit(1)
`

// probeWallTime is the default wall-clock bound for the egress probe
// container. The probe only needs a few seconds; two minutes leaves room
// for a slow container start while still bounding a hung probe.
const probeWallTime = 2 * time.Minute

// EgressProbeRequest is the input for the pre-start negative egress probe
// (F01). The probe runs in its own container, under the same enforced proxy
// profile as the agent run, before any write-mode arguments are resolved.
type EgressProbeRequest struct {
	// AttemptID scopes the probe container name (s42-probe-<attemptID>).
	AttemptID domain.ID
	Image     string
	// Workspace is the bundle workspace, mounted read-write into the
	// probe container (the probe itself writes nothing there).
	Workspace string
	// ProxyDir is the directory holding the proxy Unix socket, mounted
	// read-only so the in-container bridge can reach it.
	ProxyDir   string
	Entrypoint string
	Limits     ResourceLimits
	// WallTime bounds the probe run; zero means the default probe timeout.
	WallTime time.Duration
}

// EgressProbeResult is the outcome of the pre-start negative egress probe.
type EgressProbeResult struct {
	// InspectVerified reports whether the probe container passed the
	// pre-start docker inspect verification (same evidence as the agent
	// run's InspectVerified).
	InspectVerified bool
	// DirectBlocked reports whether the in-container negative probe
	// observed direct egress blocked (public IP and host gateway
	// unreachable) while the mediated proxy path answered.
	DirectBlocked bool
	// ProxyObserved reports whether the probe reached the proxy's
	// /s42/probe endpoint through the loopback bridge.
	ProxyObserved bool
	// Evidence is the human-readable evidence trail for the assessment.
	Evidence []string
}

// Assessment converts the probe result into the model egress assessment
// (F01): DirectGeneralEgressBlocked comes from the probe, not from the
// inspect.
func (r EgressProbeResult) Assessment() ModelEgressAssessment {
	return ModelEgressAssessment{
		DirectGeneralEgressBlocked:     r.DirectBlocked,
		RequiredModelEndpointsViaProxy: r.ProxyObserved,
		Evidence:                       append([]string(nil), r.Evidence...),
	}
}

// ProbeEgress runs the pre-start negative egress probe (F01) in its own
// container under the enforced proxy profile and returns what the probe
// observed. Error semantics:
//
//   - Execute error with InspectVerified false: the probe container never
//     passed the pre-start inspect, so the probe is inconclusive; the
//     result is discarded and the error returned (fail closed).
//   - Execute error with InspectVerified true and a non-zero exit code:
//     the probe ran and failed (direct egress reachable, or the mediated
//     path down); this is a completed probe with a negative result, so a
//     result with DirectBlocked false is returned with a nil error — the
//     caller refuses on the result, not on the error.
//   - No error: the probe observed direct egress blocked and the proxy
//     reachable; DirectBlocked is true.
func (p *DockerProvider) ProbeEgress(ctx context.Context, req EgressProbeRequest, proxy *AgenticProxy) (EgressProbeResult, error) {
	wall := req.WallTime
	if wall <= 0 {
		wall = probeWallTime
	}
	attemptID := req.AttemptID
	if attemptID == "" {
		attemptID = "probe"
	}
	out, err := p.Execute(ctx, ExecutionRequest{
		AttemptID:     attemptID,
		ContainerName: "s42-probe-" + string(attemptID),
		Role:          "probe",
		Image:         req.Image,
		Workspace:     req.Workspace,
		ProxyDir:      req.ProxyDir,
		Entrypoint:    req.Entrypoint,
		Command:       []string{"python3", "-c", egressProbeScript},
		Profile:       EnforcedProxyProfile(),
		Limits:        req.Limits,
		WallTime:      wall,
	})
	if ctxErr := ctx.Err(); ctxErr != nil {
		// The Attempt's context ended while the probe ran: the probe is
		// inconclusive, not negative. Surface the context error so the
		// failure is classified as a timeout or a cancellation.
		return EgressProbeResult{}, fmt.Errorf("egress probe interrupted: %w", ctxErr)
	}
	result := EgressProbeResult{
		InspectVerified: out.InspectVerified,
		ProxyObserved:   proxy != nil && proxy.ProbeObserved(),
	}
	if err != nil {
		if !out.InspectVerified {
			return EgressProbeResult{}, fmt.Errorf("egress probe inspect failed: %w", err)
		}
		// Completed probe with a negative result: direct egress was not
		// proven blocked (the probe container exited non-zero).
		result.Evidence = []string{"probe:inspect:verified", fmt.Sprintf("probe:exit_code:%d", out.ExitCode)}
		return result, nil
	}
	// Evidence is labelled probe: so it stays distinct from the agent
	// run's own inspect evidence when both are recorded together.
	result.DirectBlocked = true
	result.Evidence = []string{"probe:inspect:verified", "probe:egress:direct-blocked", "probe:proxy:/s42/probe:ok"}
	return result, nil
}
