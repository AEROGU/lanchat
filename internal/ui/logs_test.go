package ui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDetailedLogSetting(t *testing.T) {
	s, b := startServer(t)
	c := loggedClient(t, s)
	for _, on := range []bool{true, false} {
		body := `{"enabled":false}`
		if on {
			body = `{"enabled":true}`
		}
		resp, err := postJSON(c, base(s)+"/api/detailed-log", body)
		if err != nil {
			t.Fatal(err)
		}
		var self selfJSON
		json.NewDecoder(resp.Body).Decode(&self)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || self.DetailedLog != on || b.Self().DetailedLog != on {
			t.Errorf("enabled=%v: %d, detailedLog=%v", on, resp.StatusCode, self.DetailedLog)
		}
	}
}

// En Android el registro está en la carpeta privada de la app: se copia
// (con el anterior) a la carpeta para compartir y se pasa al "Compartir".
func TestShareLogOnAndroid(t *testing.T) {
	dir, shareDir := t.TempDir(), t.TempDir()
	logPath := filepath.Join(dir, "lanchat.log")
	var shared []string
	s, b := startServer(t, func(s *Server) {
		s.Shell = &Shell{
			OpenFile:   func(string) error { return nil },
			OpenURL:    func(string) error { return nil },
			ShareFiles: func(p []string) error { shared = slices.Clone(p); return nil },
			ShareDir:   shareDir,
		}
	})
	b.logPath = logPath
	c := loggedClient(t, s)

	open := func() int {
		resp, err := postJSON(c, base(s)+"/api/log/open", `{}`)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := open(); got != http.StatusBadRequest {
		t.Errorf("sin registro: %d", got)
	}
	os.WriteFile(logPath+".1", []byte("viejo\n"), 0o600)
	os.WriteFile(logPath, []byte("nuevo\n"), 0o600)
	if got := open(); got != http.StatusNoContent {
		t.Fatalf("con registro: %d", got)
	}
	want := filepath.Join(shareDir, "registro", logShareName)
	if !slices.Equal(shared, []string{want}) {
		t.Fatalf("compartido: %v", shared)
	}
	if got, _ := os.ReadFile(want); string(got) != "viejo\nnuevo\n" {
		t.Errorf("copia: %q", got)
	}
}
