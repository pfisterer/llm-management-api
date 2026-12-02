// Package fleet is the registry of self-enrolled inference machines (the Mac
// fleet, plus Linux hosts using the same agent) and everything around it:
// enrolment, the WireGuard peer list for the hub, the site list for the
// discovery job, script self-update and the JAMF material.
//
// Ported from the Node key broker. The registry moved from a JSON file on the
// broker's volume to Postgres; the rules stayed the same.
package fleet

import (
	"strings"
	"time"
)

// Peer is one enrolled machine. Field names follow the broker's JSON registry
// so an import is a 1:1 copy (see Import).
type Peer struct {
	Serial       string `json:"serial" gorm:"primaryKey"`
	Name         string `json:"name" gorm:"index"`
	Address      string `json:"address"`
	PublicKey    string `json:"publicKey"`
	PresharedKey string `json:"presharedKey"`
	Transport    string `json:"transport"`
	APIBase      string `json:"apiBase,omitempty"`
	APIKey       string `json:"apiKey,omitempty"`

	Hostname  string `json:"hostname"`
	PrimaryIP string `json:"primaryIp"` // address of the default route's interface, as the machine reports it
	Hardware  string `json:"hardware"`
	OSVersion string `json:"osVersion"`
	OS        string `json:"os"`
	GPU       string `json:"gpu"`
	Location  string `json:"location"`
	Operator  string `json:"operator"`
	Contact   string `json:"contact"`
	RAMMb     int    `json:"ramMb"`
	Port      int    `json:"port,omitempty"`
	// RunningContext is the context the machine's Ollama runs with, as the machine last reported it (newer enrolment scripts read it from Ollama's launchd plist); 0 = not reported. Sites takes the smaller of this and the assignment, so LiteLLM never allows a longer prompt than Ollama takes while a changed context has not reached the machine yet.
	RunningContext int `json:"runningContext,omitempty" gorm:"column:running_context"`

	// What the machine reports to serve, space-separated (models never contain spaces).
	ModelsList string `json:"-" gorm:"column:models"`
	Controls   bool   `json:"controls"`
	Busy       bool   `json:"busy"`
	Scripts    string `json:"scripts"`
	PkgVersion string `json:"pkgVersion"`

	// ModelOverride is the model an admin set for this machine in the portal; it wins over the profile and the inventory's overrides. Empty = the profile's.
	ModelOverride string `json:"modelOverride" gorm:"column:model_override"`
	// ModelError is why the machine could not pull or load its model, as it reported; empty when it could. A Strata machine also reports the progress of its setup here (see ModelSetup): that is no fault.
	ModelError string `json:"modelError" gorm:"column:model_error"`

	// The effective assignment (profile + overrides) at the last enrolment.
	Profile string  `json:"profile"`
	Model   string  `json:"model"`
	Weight  float64 `json:"weight"`
	Gate    string  `json:"gate"`
	Enabled bool    `json:"enabled"`

	Blocked bool `json:"blocked"`
	// Pending: a new machine that no fleet admin has approved yet. It is also Blocked (no tunnel, not in the peer or site list); unblocking approves it, blocking makes it an ordinary blocked machine.
	Pending bool `json:"pending"`
	// SecretHash is the SHA-256 (hex) of the machine secret handed out once at enrolment, which the machine presents at every later one. Empty for a machine whose script cannot keep one yet (see Enroll for that migration); Forget clears it with the whole entry.
	SecretHash string `json:"-" gorm:"column:secret_hash"`

	EnrolledAt time.Time  `json:"enrolledAt"`
	LastSeen   *time.Time `json:"lastSeen"`
}

// TableName pins the table name.
func (Peer) TableName() string { return "fleet_peers" }

// Models returns the reported models.
func (p Peer) Models() []string {
	if strings.TrimSpace(p.ModelsList) == "" {
		return []string{}
	}
	return strings.Fields(p.ModelsList)
}

// SetModels stores the reported models.
func (p *Peer) SetModels(m []string) { p.ModelsList = strings.Join(m, " ") }
