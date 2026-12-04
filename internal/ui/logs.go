package ui

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/AEROGU/lanchat/internal/i18n"
)

// logShareName: la copia del registro que se pasa al "Compartir" de Android
// (.txt para que cualquier app la acepte como texto).
const logShareName = "lanchat-registro.txt"

func (s *Server) handleDetailedLog(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	if err := s.b.SetDetailedLog(req.Enabled); err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, toSelfJSON(s.b.Self()))
}

// handleOpenLog abre lanchat.log (en Windows, con el Bloc de notas o el
// programa de los .log); en Android lo pasa al "Compartir" para mandarlo por
// correo o chat, porque está en la carpeta privada de la app.
func (s *Server) handleOpenLog(w http.ResponseWriter, r *http.Request) {
	path := s.b.LogPath()
	if _, err := os.Stat(path); err != nil {
		s.fail(w, http.StatusBadRequest, i18n.E("log.missing"))
		return
	}
	var err error
	switch {
	case s.Shell == nil:
		err = openPath(path)
	case s.Shell.ShareFiles == nil || s.Shell.ShareDir == "":
		err = errNoShare
	default:
		var copyPath string
		if copyPath, err = copyLogForShare(path, filepath.Join(s.Shell.ShareDir, "registro")); err == nil {
			err = s.Shell.ShareFiles([]string{copyPath})
		}
	}
	if err != nil {
		s.fail(w, http.StatusBadRequest, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// copyLogForShare junta el registro anterior (lanchat.log.1, si hay) y el
// actual en dir/logShareName, que la app puede pasar a otras apps.
func copyLogForShare(path, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, logShareName)
	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	for _, src := range []string{path + ".1", path} {
		in, err := os.Open(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			_, err = io.Copy(out, in)
			in.Close()
		}
		if err != nil {
			out.Close()
			return "", err
		}
	}
	return dst, out.Close()
}
