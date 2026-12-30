package probe

import (
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
)

// NewLoopbackGate creates an isolated generation for a short, static demo.
// Missing services satisfy the simulated health check but have no eligible boot.
// No grants can be installed on an existing gateway.
func NewLoopbackGate(playerBoot, roomBoot string, until time.Time) (*admission.Gate, func()) {
	var playerBoots, roomBoots []string
	if playerBoot != "" {
		playerBoots = []string{playerBoot}
	}
	if roomBoot != "" {
		roomBoots = []string{roomBoot}
	}
	return NewLoopbackGateWithBoots(playerBoots, roomBoots, until)
}

// NewLoopbackGateWithBoots creates an isolated generation for a short, static
// multi-boot demo (such as multi-SID gateways sharing one Player discovery).
func NewLoopbackGateWithBoots(playerBoots, roomBoots []string, until time.Time) (*admission.Gate, func()) {
	g := admission.New()
	pBoots := make(map[string]time.Time, len(playerBoots))
	for _, b := range playerBoots {
		if b != "" {
			pBoots[b] = until
		}
	}
	rBoots := make(map[string]time.Time, len(roomBoots))
	for _, b := range roomBoots {
		if b != "" {
			rBoots[b] = until
		}
	}
	if (len(pBoots) == 0 && len(rBoots) == 0) || until.After(time.Now().Add(20*time.Second)) {
		return g, func() {}
	}
	p, r := scopeKey{g, player}, scopeKey{g, room}
	publish := func(k scopeKey, check admission.Check, boots map[string]time.Time) {
		if len(boots) == 0 {
			g.ReportUntil(check, until, nil)
			return
		}
		k.publish(check, boots)
	}
	publish(p, admission.Player, pBoots)
	publish(r, admission.Room, rBoots)
	g.ReportUntil(admission.Publication, until, nil)
	g.ReportUntil(admission.Registration, until, nil)
	return g, func() {
		g.Report(admission.Registration, false)
		p.publish(admission.Player, nil)
		r.publish(admission.Room, nil)
	}
}
