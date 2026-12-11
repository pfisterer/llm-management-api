package fleet

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// A pilot runtime replaces Ollama on single Macs of the fleet, opt-in per serial number (fleet.overrides.<serial>.runtime), to measure another inference server on the same hardware before anything changes for users. The fleet script runs it under Ollama's LaunchDaemon label, so the gate (someone works at the Mac -> stop) and the tunnel's restarts work unchanged; until the runtime and its model are ready on the Mac, Ollama keeps serving as before. Two 35B models do not fit next to each other in 48 GB, so the runtime replaces Ollama rather than running beside it.
//
// Discovery registers such a machine under the pilot name of its runtime (PilotModelName, e.g. pilot-omlx) and nothing else: no passthrough name, no inventory member, no classification, so no user traffic reaches it through chat-default, chat-fast, code, agent or embedding until the runtime is released deliberately.

// RuntimeOMLX is oMLX (github.com/jundot/omlx): an MLX server for Apple Silicon with continuous batching (mlx-lm's BatchGenerator), a paged prefix cache on the SSD, an OpenAI-compatible API and the native Qwen3.5/3.6 tool-call parser; shipped as a signed app with its own Python, so the Mac needs neither Homebrew nor the Command Line Tools.
const RuntimeOMLX = "omlx"

// runtimeDefaults is what a machine runs when its override names the runtime only. The fleet script knows the checksums of exactly these releases (dhbw-llm-enroll.sh, omlx_dmg_sha); a new version needs both sides.
type runtimeDefaults struct {
	Version string
	// Model is a Hugging Face repository in MLX format, pinned to a revision with "@<commit>" so every pilot Mac measures the same files.
	Model string
	// MaxConcurrent is how many requests the runtime works on at the same time unless the override sets parallel (oMLX's --max-concurrent-requests; its own default is 8, 4 leaves room for 128k contexts in 48 GB).
	MaxConcurrent int
}

var runtimes = map[string]runtimeDefaults{
	// Qwen3.6-35B-A3B in MLX 4 bit (20.4 GB), the counterpart of Ollama's qwen3.6:35b-a3b-coding-nvfp4 (21 GB) on the 48 GB Macs. Revision of 16.04.2026.
	RuntimeOMLX: {Version: "0.8.5", Model: "mlx-community/Qwen3.6-35B-A3B-4bit@38740b847e4cb78f352aba30aa41c76e08e6eb46", MaxConcurrent: 4},
}

// Runtimes lists the pilot runtimes the fleet script knows, sorted.
func Runtimes() []string { return slices.Sorted(maps.Keys(runtimes)) }

// PilotModelName is the only name discovery registers a machine running the runtime under: outside every alias users are sent to.
func PilotModelName(runtime string) string { return "pilot-" + runtime }

var (
	// A release name the script puts into a download URL as root: digits, dots and a pre-release suffix (0.8.6rc1), nothing else.
	runtimeVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+[a-z0-9.]{0,12}$`)
	// A Hugging Face repository "org/name", optionally pinned "@<40 hex commit>". It ends up in a download URL and a directory name on the Mac.
	runtimeModelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}/[A-Za-z0-9][A-Za-z0-9_.-]{0,95}(@[0-9a-f]{40})?$`)
)

// runtimeProblem says why the runtime part of an override is not acceptable, "" when it is (or when there is none).
func runtimeProblem(o Override) string {
	if o.Runtime == nil {
		if o.RuntimeVersion != nil || o.RuntimeModel != nil || o.RuntimePort != nil {
			return "runtimeVersion, runtimeModel and runtimePort need runtime"
		}
		return ""
	}
	if _, ok := runtimes[*o.Runtime]; !ok {
		return fmt.Sprintf("runtime %q is none the fleet script knows (%s)", *o.Runtime, strings.Join(Runtimes(), ", "))
	}
	if o.RuntimeVersion != nil && !runtimeVersionRE.MatchString(*o.RuntimeVersion) {
		return fmt.Sprintf("runtimeVersion %q is not x.y.z", *o.RuntimeVersion)
	}
	if o.RuntimeModel != nil && !runtimeModelRE.MatchString(*o.RuntimeModel) || o.RuntimeModel != nil && strings.Contains(*o.RuntimeModel, "..") {
		return fmt.Sprintf("runtimeModel %q is no Hugging Face repository org/name[@commit]", *o.RuntimeModel)
	}
	if o.RuntimePort != nil && (*o.RuntimePort < 1024 || *o.RuntimePort > 65535) {
		return fmt.Sprintf("runtimePort %d is not between 1024 and 65535 (the server runs unprivileged)", *o.RuntimePort)
	}
	if o.Model != nil && IsStrata(*o.Model) {
		return "runtime and a strata model exclude each other"
	}
	return ""
}

// EnrollRuntime is the `runtime` part of the enrolment answer, set only for a Mac of the fleet in the tunnel whose override names a pilot runtime and that has no strata model (a strata model set in the portal wins); absent for every other machine, which then behaves exactly as before.
type EnrollRuntime struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// Model: Hugging Face repository, optionally "@<commit>".
	Model string `json:"model"`
	// Port the runtime binds on the tunnel address (default: the fleet's port, the one the hub's firewall lets through; another one needs it in nftables-llmaas.conf.j2, which takes it from the overrides).
	Port          int `json:"port"`
	MaxConcurrent int `json:"maxConcurrent"`
	// Alias is the pilot name discovery registers the machine under.
	Alias string `json:"alias"`
}

// runtimeFor is the pilot runtime of a serial from its override, with the defaults filled in; false when the override names none.
func (c Config) runtimeFor(serial string) (EnrollRuntime, bool) {
	o, ok := c.Overrides[serial]
	if !ok || o.Runtime == nil {
		return EnrollRuntime{}, false
	}
	d, ok := runtimes[*o.Runtime]
	if !ok {
		return EnrollRuntime{}, false
	}
	r := EnrollRuntime{Name: *o.Runtime, Version: d.Version, Model: d.Model, Port: c.Port, MaxConcurrent: d.MaxConcurrent, Alias: PilotModelName(*o.Runtime)}
	if o.RuntimeVersion != nil {
		r.Version = *o.RuntimeVersion
	}
	if o.RuntimeModel != nil {
		r.Model = *o.RuntimeModel
	}
	if o.RuntimePort != nil {
		r.Port = *o.RuntimePort
	}
	if o.Parallel != nil {
		r.MaxConcurrent = *o.Parallel
	}
	return r, true
}

// runtimeMachine: the fleet script controls this machine's inference service (a Mac in the tunnel), so a runtime applies to it.
func runtimeMachine(p Peer) bool { return p.Transport != "direct" && p.OS == "darwin" && p.Controls }

// runtimeKey is the API key of one machine's pilot runtime (oMLX refuses to bind to a non-loopback address without one): derived from the fleet's API key and the serial like strataKey, but in its own domain, so it differs from the machine's strata key. Empty when the fleet has no API key (the script then does not switch).
func (c Config) runtimeKey(serial string) string {
	if c.APIKey == "" {
		return ""
	}
	m := hmac.New(sha256.New, []byte(c.APIKey))
	m.Write([]byte("runtime/" + serial))
	return "pilot-" + hex.EncodeToString(m.Sum(nil))
}
