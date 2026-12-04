//go:build !android

// La ventana (Edge), la bandeja y las notificaciones de escritorio. En
// Android las reemplaza la app nativa (ver mobile/).

package ui

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"fyne.io/systray"

	"github.com/AEROGU/lanchat/internal/app"
	"github.com/AEROGU/lanchat/internal/config"
	"github.com/AEROGU/lanchat/internal/i18n"
	"github.com/AEROGU/lanchat/internal/icon"
	"github.com/AEROGU/lanchat/internal/platform"
	"github.com/AEROGU/lanchat/internal/update"
)

const (
	iconFileName = "icon.png"
	// toastSize: ícono de las notificaciones.
	toastSize      = 128
	edgeProfileDir = "edge"
	// shareDirName: dentro de la carpeta de datos, donde se preparan los .zip
	// de las carpetas recibidas para copiarlas al portapapeles.
	shareDirName = "share"
	// reopenGuard evita abrir dos ventanas si el usuario hace doble clic en la
	// bandeja antes de que la primera termine de cargar.
	reopenGuard = 5 * time.Second
	// shutdownTimeout: espera máxima a las peticiones en curso al salir.
	shutdownTimeout = 5 * time.Second
)

type Options struct {
	// Dir es la carpeta de datos; vacío = %APPDATA%\LanChat.
	Dir string
	// CustomDir: Dir se eligió con -dir (pruebas, otra copia). Entonces no se
	// pregunta por el inicio con Windows, para no reemplazar el de la
	// instalación normal.
	CustomDir bool
	// Hidden arranca solo en la bandeja, sin abrir la ventana (inicio con Windows).
	Hidden bool
	Log    *slog.Logger
	// LogLevel: ver app.Options.LogLevel.
	LogLevel *slog.LevelVar
}

type gui struct {
	app        *app.App
	srv        *Server
	notifier   *notifier
	log        *slog.Logger
	profileDir string

	mu       sync.Mutex
	lastOpen time.Time
	ready    bool // la bandeja ya existe
	unread   int
	// retitleTray vuelve a poner los textos del menú (al cambiar el idioma).
	retitleTray func()
}

// RunGUI arranca LanChat con ventana, bandeja y notificaciones, y bloquea
// hasta que el usuario elige "Salir". Si ya hay una instancia abierta, le pide
// que muestre su ventana y termina.
func RunGUI(o Options) error {
	if o.Dir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			return err
		}
		o.Dir = d
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return err
	}
	if running, err := signalRunning(o.Dir); err != nil {
		o.Log.Warn("buscando otra instancia", "err", err)
	} else if running {
		o.Log.Info("LanChat ya estaba abierto; se mostró su ventana")
		return nil
	}

	a, err := app.New(app.Options{Dir: o.Dir, Log: o.Log, LogLevel: o.LogLevel, IdleTime: platform.IdleTime})
	if err != nil {
		return err
	}
	srv, err := Listen(a, o.Log)
	if err != nil {
		return err
	}
	iconPath := filepath.Join(o.Dir, iconFileName)
	if err := os.WriteFile(iconPath, icon.PNG(toastSize, false), 0o600); err != nil {
		o.Log.Warn("guardando icono", "err", err)
	}

	// Con -dir (pruebas, otra copia) no se ofrece el inicio con Windows, para
	// no reemplazar el de la instalación normal.
	if o.CustomDir {
		srv.AutostartArgs = []string{"-dir", o.Dir}
	} else {
		srv.AutostartPrompt = true
	}

	g := &gui{app: a, srv: srv, log: o.Log, profileDir: filepath.Join(o.Dir, edgeProfileDir)}
	srv.OnOpen = g.show
	srv.ShareDir = filepath.Join(o.Dir, shareDirName)
	srv.OnQuit = systray.Quit
	srv.OnUnreadChanged = g.setUnread
	srv.OnLanguageChanged = g.languageChanged
	g.notifier = newNotifier(iconPath, g.showChat, o.Log)
	if runtime.GOOS == "windows" {
		srv.Updates = &UpdatePlatform{
			Asset:   update.ZipName,
			Dir:     filepath.Join(os.TempDir(), "LanChat-update"),
			Install: g.installUpdate,
			Notify:  func(title, body string) { go g.notifier.notify(title, body, "") },
		}
	}
	if total, err := a.TotalUnread(context.Background()); err == nil {
		g.unread = total
	}

	if err := writeInstance(o.Dir, srv.Port(), srv.Token()); err != nil {
		o.Log.Warn("registrando instancia", "err", err)
	}
	defer removeInstance(o.Dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()
	srv.StartUpdates(ctx)

	runErr := make(chan error, 1)
	go func() {
		err := a.Run(ctx)
		if ctx.Err() == nil { // terminó sin que el usuario pidiera salir
			systray.Quit()
		}
		runErr <- err
	}()

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for ev := range a.Events() {
			srv.Publish(ctx, ev)
			g.maybeNotify(ctx, ev)
		}
	}()

	systray.Run(func() { g.onTrayReady(o.Hidden) }, nil)

	cancel()
	err = <-runErr
	<-eventsDone
	sctx, scancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer scancel()
	return errors.Join(err, srv.Shutdown(sctx), <-serveErr)
}

func (g *gui) onTrayReady(hidden bool) {
	systray.SetTitle("LanChat")
	systray.SetOnTapped(g.show)
	open := systray.AddMenuItem(i18n.T("tray.open"), i18n.T("tray.openTip"))
	systray.AddSeparator()
	quit := systray.AddMenuItem(i18n.T("tray.quit"), i18n.T("tray.quitTip"))
	retitle := func() {
		open.SetTitle(i18n.T("tray.open"))
		open.SetTooltip(i18n.T("tray.openTip"))
		quit.SetTitle(i18n.T("tray.quit"))
		quit.SetTooltip(i18n.T("tray.quitTip"))
	}
	go func() {
		for {
			select {
			case <-open.ClickedCh:
				g.show()
			case <-quit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()

	g.mu.Lock()
	g.ready = true
	g.retitleTray = retitle
	unread := g.unread
	g.mu.Unlock()
	g.applyTray(unread)

	if !hidden {
		g.show()
	}
}

// show trae al frente la ventana o la abre si no hay ninguna.
func (g *gui) show() { g.showChat("") }

// showChat es show abriendo además esa conversación (la de la notificación
// en la que se hizo clic; "" = la que esté abierta).
func (g *gui) showChat(chat string) {
	if g.srv.HasWindow() {
		if chat != "" {
			g.srv.OpenChat(chat)
		}
		if !focusWindow() {
			g.srv.Focus()
		}
		return
	}
	g.mu.Lock()
	if time.Since(g.lastOpen) < reopenGuard {
		g.mu.Unlock()
		return
	}
	g.lastOpen = time.Now()
	g.mu.Unlock()
	if err := openWindow(g.srv.LaunchChatURL(chat), g.profileDir); err != nil {
		g.log.Error("abriendo la ventana", "err", err)
	}
}

// installUpdate pone el ejecutable del zip descargado en lugar del actual y
// abre la versión nueva, que espera a que esta se cierre (-updated).
func (g *gui) installUpdate(zipPath, version string) error {
	exe, err := platform.Executable()
	if err != nil {
		return err
	}
	err = update.Install(zipPath, exe, runtime.GOARCH)
	os.RemoveAll(filepath.Dir(zipPath)) // el zip ya no hace falta
	if err != nil {
		return err
	}
	args := append([]string{"-" + platform.UpdatedFlag, strconv.Itoa(os.Getpid())}, g.srv.AutostartArgs...)
	if !g.srv.HasWindow() {
		args = append(args, "-"+platform.TrayFlag)
	}
	if err := exec.Command(exe, args...).Start(); err != nil {
		update.Rollback(exe)
		return i18n.E("update.newDidntStart", "err", err)
	}
	g.log.Info("versión nueva instalada; reiniciando", "version", version)
	g.srv.quit()
	return nil
}

func (g *gui) setUnread(total int) {
	g.mu.Lock()
	g.unread = total
	ready := g.ready
	g.mu.Unlock()
	if ready {
		g.applyTray(total)
	}
}

func (g *gui) applyTray(unread int) {
	systray.SetIcon(icon.ICO(unread > 0))
	if unread > 0 {
		systray.SetTooltip(i18n.T("tray.unread", "n", unread))
	} else {
		systray.SetTooltip("LanChat")
	}
}

func (g *gui) maybeNotify(ctx context.Context, ev any) {
	if n, ok := g.srv.Notification(ctx, ev); ok {
		go g.notifier.notify(n.Title, n.Body, n.Chat)
	}
}

// languageChanged traduce la bandeja al idioma nuevo.
func (g *gui) languageChanged(string) {
	g.mu.Lock()
	ready, unread, retitle := g.ready, g.unread, g.retitleTray
	g.mu.Unlock()
	if ready && retitle != nil {
		retitle()
		g.applyTray(unread)
	}
}
