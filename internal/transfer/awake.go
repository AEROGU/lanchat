package transfer

import (
	"time"

	"github.com/AEROGU/lanchat/internal/store"
)

// awakeWindow: después de ofrecer archivos, cuánto tiempo se mantiene
// despierto el equipo (Config.KeepAwake) esperando a que el otro acepte. Un
// teléfono dormido no responde a la descarga; mantenerlo despierto las 24 h
// que dura la oferta gastaría demasiada batería.
const awakeWindow = 15 * time.Minute

// awakeState decide si este equipo debe mantenerse despierto: mientras envía
// un archivo, o durante awakeWindow después de ofrecer algo que aún no terminó.
// Lo protege Service.mu.
type awakeState struct {
	sending int
	// offers: ofertas salientes sin terminar y hasta cuándo esperarlas despierto.
	offers map[string]time.Time
	on     bool
}

// awakeOffer anota una oferta saliente hecha en at.
func (s *Service) awakeOffer(id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awake.offers == nil {
		s.awake.offers = map[string]time.Time{}
	}
	if until := at.Add(awakeWindow); until.After(time.Now()) {
		s.awake.offers[id] = until
	}
	s.updateAwakeLocked()
}

// awakeForget: la oferta terminó (completada, cancelada, rechazada o caducada).
func (s *Service) awakeForget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.awake.offers, id)
	s.updateAwakeLocked()
}

func (s *Service) sendStarted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awake.sending++
	s.updateAwakeLocked()
}

func (s *Service) sendEnded() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awake.sending--
	s.updateAwakeLocked()
}

// pruneAwake olvida las ofertas que ya llevan más de awakeWindow esperando.
func (s *Service) pruneAwake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, until := range s.awake.offers {
		if !now.Before(until) {
			delete(s.awake.offers, id)
		}
	}
	s.updateAwakeLocked()
}

// seedAwake retoma, al arrancar, las ofertas salientes recientes sin terminar.
func (s *Service) seedAwake(ts []store.Transfer) {
	for _, t := range ts {
		if t.Outgoing && !t.State.Final() {
			s.awakeOffer(t.ID, t.ExpiresAt.Add(-offerTTL))
		}
	}
}

// updateAwakeLocked avisa a KeepAwake si cambió lo que hace falta. Se llama
// con s.mu tomado; KeepAwake no debe bloquear (ver mobile.Host).
func (s *Service) updateAwakeLocked() {
	on := !s.closed && (s.awake.sending > 0 || len(s.awake.offers) > 0)
	if on == s.awake.on || s.cfg.KeepAwake == nil {
		s.awake.on = on
		return
	}
	s.awake.on = on
	s.log.Debug("mantener despierto", "on", on, "sending", s.awake.sending, "offers", len(s.awake.offers))
	s.cfg.KeepAwake(on)
}
