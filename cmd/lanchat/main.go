// Comando lanchat: mensajería en la LAN. Por defecto abre la ventana y queda
// en la bandeja del sistema; con -console funciona desde la consola.
package main

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/AEROGU/lanchat/internal/app"
	"github.com/AEROGU/lanchat/internal/config"
	"github.com/AEROGU/lanchat/internal/i18n"
	"github.com/AEROGU/lanchat/internal/platform"
	"github.com/AEROGU/lanchat/internal/protocol"
	"github.com/AEROGU/lanchat/internal/ui"
	"github.com/AEROGU/lanchat/internal/update"
	"github.com/AEROGU/lanchat/internal/version"
)

const (
	// maxLogSize: al superarlo, el registro anterior pasa a lanchat.log.1.
	maxLogSize = 1 << 20
	// updatedWait: lo máximo que la versión nueva espera a que se cierre la
	// anterior tras actualizarse.
	updatedWait = 30 * time.Second
)

func main() {
	dir := flag.String("dir", "", `carpeta de datos (por defecto %APPDATA%\LanChat)`)
	debug := flag.Bool("debug", false, "registro detallado en la consola en vez de lanchat.log")
	consoleMode := flag.Bool("console", false, "usar desde la consola, sin ventana")
	tray := flag.Bool(platform.TrayFlag, false, "arrancar solo en la bandeja, sin abrir la ventana")
	legacyTray := flag.Bool(platform.LegacyTrayFlag, false, "nombre anterior de -"+platform.TrayFlag)
	firewallOp := flag.String("firewall", "", "add o remove: regla del Firewall de Windows (pide permiso de administrador)")
	elevated := flag.Bool(elevatedFlag, false, "uso interno: proceso relanzado como administrador")
	showVersion := flag.Bool("version", false, "mostrar la versión y salir")
	uninstallOp := flag.Bool(platform.UninstallFlag, false, "desinstalar LanChat de este equipo (pregunta antes de borrar)")
	updatedFrom := flag.Int(platform.UpdatedFlag, 0, "uso interno: proceso de la versión anterior, tras actualizarse")
	flag.Parse()
	// Hasta saber la carpeta de datos (y el idioma elegido en Ajustes), el
	// del sistema.
	i18n.SetCurrent(i18n.Match(i18n.System()...))

	if *showVersion {
		fmt.Printf("%s %s (protocolo v%d)\n%s\n%s\n%s\n", version.Name, version.App, protocol.Version,
			version.Copyright, i18n.T("about.license"), version.Repository)
		return
	}
	if *firewallOp != "" {
		os.Exit(runFirewall(*firewallOp, *elevated))
	}
	customDir := *dir != ""
	if *dir == "" {
		d, err := config.DefaultDir()
		if err != nil {
			ui.ShowError(i18n.T("main.noDataDir", "err", err))
			os.Exit(1)
		}
		*dir = d
	}
	i18n.SetCurrent(i18n.Resolve(config.PeekLanguage(*dir), i18n.System()))

	if *uninstallOp {
		os.Exit(runUninstall(*dir, customDir))
	}

	// Info salvo que se active el registro detallado en Ajustes (la app lo
	// cambia); con -debug, siempre Debug.
	level := new(slog.LevelVar)
	appLevel := level
	if *debug {
		level.Set(slog.LevelDebug)
		appLevel = nil
	}

	if *consoleMode {
		log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
		if err := runConsole(*dir, log); err != nil {
			log.Error(err.Error())
			os.Exit(1)
		}
		return
	}

	out := io.Writer(os.Stderr)
	if !*debug {
		f, err := openLog(*dir)
		if err == nil {
			defer f.Close()
			out = f
		}
	}
	log := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
	log.Info("iniciando", "version", version.App)
	afterUpdate(*updatedFrom, log)
	if err := ui.RunGUI(ui.Options{Dir: *dir, CustomDir: customDir, Hidden: *tray || *legacyTray, Log: log, LogLevel: appLevel}); err != nil {
		log.Error(err.Error())
		ui.ShowError(i18n.T("main.startFailed", "err", err))
		os.Exit(1)
	}
}

// afterUpdate termina una actualización: espera a que se cierre la versión
// anterior (pid) y borra su ejecutable, que quedó como .old junto a este.
func afterUpdate(pid int, log *slog.Logger) {
	if pid > 0 {
		log.Info("actualizado; esperando a que se cierre la versión anterior", "pid", pid)
		platform.WaitExit(pid, updatedWait)
	}
	if exe, err := platform.Executable(); err == nil {
		update.RemoveOld(exe)
	}
}

// openLog abre lanchat.log para agregar; si creció demasiado, lo rota.
func openLog(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, app.LogFileName)
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxLogSize {
		os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}
