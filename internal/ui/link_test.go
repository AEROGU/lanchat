package ui

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

// webLink: solo se abren direcciones http(s) con equipo.
func TestWebLink(t *testing.T) {
	ok := []string{
		"https://ejemplo.com",
		"http://192.168.1.5:8080/a?b=c#d",
		"https://es.wikipedia.org/wiki/Go_(lenguaje)",
	}
	for _, u := range ok {
		if got, valid := webLink(u); !valid || got != u {
			t.Errorf("webLink(%q) = %q, %v", u, got, valid)
		}
	}
	bad := []string{
		"", "ejemplo.com", "file:///C:/Windows/System32/calc.exe", `C:\Windows\notepad.exe`,
		"javascript:alert(1)", "https://", "http:ejemplo.com", "https://a.com/ b",
		"https://a.com/\x00", "https://a.com/\x7f", "mailto:a@b.c",
	}
	for _, u := range bad {
		if got, valid := webLink(u); valid {
			t.Errorf("webLink(%q) = %q: debía rechazarse", u, got)
		}
	}
}

// /api/open-link abre en el navegador solo enlaces web válidos.
func TestOpenLink(t *testing.T) {
	var (
		mu     sync.Mutex
		opened []string
	)
	record := func(p string) error {
		mu.Lock()
		defer mu.Unlock()
		opened = append(opened, p)
		return nil
	}
	s, _ := startServer(t, func(s *Server) { s.Shell = &Shell{OpenFile: record, OpenURL: record} })
	c := loggedClient(t, s)
	cases := []struct {
		body string
		want int
	}{
		{`{"url":"https://ejemplo.com/a"}`, http.StatusNoContent},
		{`{"url":"file:///C:/Windows/notepad.exe"}`, http.StatusBadRequest},
		{`{"url":"C:\\Windows\\notepad.exe"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		resp, err := postJSON(c, base(s)+"/api/open-link", tc.body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d, quería %d", tc.body, resp.StatusCode, tc.want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"https://ejemplo.com/a"}; !slices.Equal(opened, want) {
		t.Errorf("abiertos = %v, quería %v", opened, want)
	}
}

// La ventana que abre una notificación recibe la conversación en el fragmento
// de la dirección (#open=…) después de cambiar el token por la cookie.
func TestLaunchChatURL(t *testing.T) {
	s, _ := startServer(t)
	if s.LaunchChatURL("") != s.LaunchURL() {
		t.Error("sin conversación debía ser LaunchURL")
	}
	c := &http.Client{Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(s.LaunchChatURL(roomViewPrefix + "r 1"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	location := resp.Header.Get("Location")
	if want := "/#open=room%3Ar+1"; location != want {
		t.Errorf("redirige a %q, quería %q", location, want)
	}
}
