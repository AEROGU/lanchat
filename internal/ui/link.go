package ui

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/AEROGU/lanchat/internal/i18n"
)

// maxLinkLen limita la dirección que se pasa al navegador.
const maxLinkLen = 4096

// webLink valida un enlace de un mensaje antes de abrirlo en el navegador:
// solo direcciones http o https con equipo, sin espacios ni caracteres de
// control. El texto viene de otra persona, así que nunca se abre otra cosa
// (archivos, programas, file://…).
func webLink(raw string) (string, bool) {
	if len(raw) > maxLinkLen || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", false
	}
	return u.String(), true
}

// handleOpenLink abre en el navegador del usuario un enlace de un mensaje.
func (s *Server) handleOpenLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	link, ok := webLink(req.URL)
	if !ok {
		s.fail(w, http.StatusBadRequest, i18n.E("server.badLink"))
		return
	}
	if err := s.openURL(link); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// OpenChat pide a las ventanas abiertas que pasen al frente y muestren esa
// conversación (el ID del contacto o "room:" + el de la sala), como al tocar
// la notificación de un mensaje.
func (s *Server) OpenChat(chat string) {
	s.hub.broadcast("openchat", map[string]string{"chat": chat})
}

// LaunchChatURL es como LaunchURL, pero la ventana abre esa conversación en
// cuanto carga.
func (s *Server) LaunchChatURL(chat string) string {
	if chat == "" {
		return s.LaunchURL()
	}
	return s.LaunchURL() + "&" + openParam + "=" + url.QueryEscape(chat)
}

// openParam es el parámetro de LaunchChatURL; al cambiar el token por la
// cookie pasa al fragmento (#open=…), que la página lee y borra.
const openParam = "open"
