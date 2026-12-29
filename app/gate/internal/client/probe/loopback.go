package probe

import (
	"time"

	"github.com/go-pantheon/janus/app/gate/internal/admission"
)

// NewLoopbackGate creates an isolated generation for a short, static demo.
// Missing services satisfy the simulated health check but have no eligible boot.
// No grants can be installed on an existing gateway.
func NewLoopbackGate(playerBoot, roomBoot string, until time.Time) (*admission.Gate, func()) {
	g := admission.New()
	if (playerBoot == "" && roomBoot == "") || until.After(time.Now().Add(20*time.Second)) {
		return g, func() {}
	}
	p, r := scopeKey{g, player}, scopeKey{g, room}
	publish := func(k scopeKey, check admission.Check, boot string) {
		if boot == "" {
			g.ReportUntil(check, until, nil)
			return
		}
		k.publish(check, map[string]time.Time{boot: until})
	}
	publish(p, admission.Player, playerBoot)
	publish(r, admission.Room, roomBoot)
	g.ReportUntil(admission.Publication, until, nil)
	g.ReportUntil(admission.Registration, until, nil)
	return g, func() {
		g.Report(admission.Registration, false)
		p.publish(admission.Player, nil)
		r.publish(admission.Room, nil)
	}
}
