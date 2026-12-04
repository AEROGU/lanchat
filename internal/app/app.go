// Package app une descubrimiento, almacenamiento, servidor entre equipos, chat
// y transferencias de archivos.
// Es lo único que usa la interfaz (web o consola).
package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/AEROGU/lanchat/internal/chat"
	"github.com/AEROGU/lanchat/internal/config"
	"github.com/AEROGU/lanchat/internal/discovery"
	"github.com/AEROGU/lanchat/internal/i18n"
	"github.com/AEROGU/lanchat/internal/identity"
	"github.com/AEROGU/lanchat/internal/peer"
	"github.com/AEROGU/lanchat/internal/protocol"
	"github.com/AEROGU/lanchat/internal/store"
	"github.com/AEROGU/lanchat/internal/transfer"
	"github.com/AEROGU/lanchat/internal/version"
)

// LogFileName es el registro, dentro de la carpeta de datos (lo abren
// cmd/lanchat y mobile).
const LogFileName = "lanchat.log"

const (
	dbFileName = "lanchat.db"
	// stagingDirName guarda copias temporales de archivos arrastrados a la ventana.
	stagingDirName = "outbox"
	// shutdownTimeout: espera máxima a que terminen las peticiones en curso al cerrar.
	shutdownTimeout = 5 * time.Second
	eventBuffer     = 256
	// autoAwayAfter: sin usar la PC este tiempo, se anuncia Ausente.
	autoAwayAfter = 10 * time.Minute
	// idleCheckInterval: cada cuánto se revisa la inactividad.
	idleCheckInterval = 30 * time.Second
)

type Options struct {
	// Dir es la carpeta de datos; vacío = %APPDATA%\LanChat.
	Dir string
	// Hostname vacío = el del sistema.
	Hostname string
	Log      *slog.Logger
	// LogLevel, si no es nil, es el nivel del handler de Log: la app lo pone en
	// Debug o Info según el ajuste "registro detallado" (Config.DetailedLog).
	LogLevel *slog.LevelVar
	// HTTPAddr y Tune permiten a las pruebas usar loopback y puertos libres.
	HTTPAddr string
	Tune     func(*discovery.Config)
	// IdleTime dice cuánto lleva el usuario sin usar la PC (platform.IdleTime);
	// nil desactiva el ausente automático (modo consola).
	IdleTime func() (time.Duration, error)
	// IdleCheckInterval: cada cuánto se consulta IdleTime (0 = idleCheckInterval).
	IdleCheckInterval time.Duration
	// GossipInterval: cada cuánto se piden las listas de equipos (0 = gossipInterval).
	GossipInterval time.Duration
	// LocalNets: las redes de este equipo cuando el sistema no deja leer las
	// interfaces (Android); ver discovery.Config.LocalNets.
	LocalNets func() []netip.Prefix
	// SystemLanguages son los idiomas del sistema en orden de preferencia
	// (nil = i18n.System(); Android los informa la app).
	SystemLanguages []string
	// KeepAwake, si no es nil, pide mantener despiertos la CPU y el Wi-Fi
	// mientras haya envíos de archivos pendientes (ver transfer.Config.KeepAwake).
	KeepAwake func(on bool)
}

type App struct {
	dir      string
	host     string
	log      *slog.Logger
	logLevel *slog.LevelVar
	store    *store.Store
	srv      *peer.Server
	disc     *discovery.Service
	chat     *chat.Service
	transfer *transfer.Service

	// events lleva discovery.Event, chat.Event y transfer.Event.
	events chan any

	idleTime    func() (time.Duration, error)
	idleCheck   time.Duration
	gossipEvery time.Duration
	http        *http.Client
	identity    *identity.Identity
	photos      *photos
	// sysLangs son los idiomas del sistema (Options.SystemLanguages).
	sysLangs []string

	mu  sync.Mutex
	cfg *config.Config
	// idle: el ausente automático está activo ahora.
	idle bool
}

func New(o Options) (a *App, err error) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Dir == "" {
		if o.Dir, err = config.DefaultDir(); err != nil {
			return nil, err
		}
	}
	cfg, err := config.Load(o.Dir)
	if err != nil {
		return nil, err
	}
	if o.SystemLanguages == nil {
		o.SystemLanguages = i18n.System()
	}
	i18n.SetCurrent(i18n.Resolve(cfg.Language, o.SystemLanguages))
	if o.Hostname == "" {
		if o.Hostname, err = os.Hostname(); err != nil {
			o.Log.Warn("no se pudo leer el hostname; se mostrará la IP", "err", err)
		}
	}

	var closers []func()
	defer func() {
		if err != nil {
			for i := len(closers) - 1; i >= 0; i-- {
				closers[i]()
			}
		}
	}()

	st, err := store.Open(filepath.Join(o.Dir, dbFileName))
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() { st.Close() })
	photoIDs, err := st.PhotoIDs(context.Background())
	if err != nil {
		return nil, err
	}

	id, err := identity.Load(o.Dir, cfg.ID)
	if err != nil {
		return nil, err
	}

	addr := o.HTTPAddr
	if addr == "" {
		addr = fmt.Sprintf(":%d", cfg.HTTPPort)
	}
	srv, err := peer.Listen(addr, id)
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() { srv.Close() })

	dcfg := discovery.Config{
		ID:          cfg.ID,
		Name:        cfg.Name,
		Hostname:    o.Hostname,
		UDPPort:     cfg.UDPPort,
		HTTPPort:    srv.Port(),
		ManualPeers: cfg.ManualPeers,
		Fingerprint: id.Fingerprint,
		Photo:       photoIDs[cfg.ID],
		Status:      cfg.Status,
		StatusText:  cfg.StatusText,
		LocalNets:   o.LocalNets,
	}
	if o.Tune != nil {
		o.Tune(&dcfg)
	}
	disc, err := discovery.New(dcfg, o.Log)
	if err != nil {
		return nil, err
	}

	ch := chat.New(chat.Identity{ID: cfg.ID, Hostname: o.Hostname, Name: disc.Name},
		st, disc, peer.NewClient(id), o.Log)
	ch.Register(srv)

	a = &App{
		dir:         o.Dir,
		host:        o.Hostname,
		log:         o.Log,
		logLevel:    o.LogLevel,
		store:       st,
		srv:         srv,
		disc:        disc,
		chat:        ch,
		events:      make(chan any, eventBuffer),
		cfg:         cfg,
		sysLangs:    o.SystemLanguages,
		idleTime:    o.IdleTime,
		idleCheck:   cmp.Or(o.IdleCheckInterval, idleCheckInterval),
		gossipEvery: cmp.Or(o.GossipInterval, gossipInterval),
		http:        peer.NewClient(id),
		identity:    id,
		photos:      newPhotos(photoIDs),
	}
	srv.Handle("GET "+protocol.RoutePhoto, http.HandlerFunc(a.handlePhoto))
	srv.Handle("GET "+protocol.RoutePeers, http.HandlerFunc(a.handlePeers))
	a.transfer = transfer.New(transfer.Config{
		StagingDir:  filepath.Join(o.Dir, stagingDirName),
		DownloadDir: a.configuredDownloadDir,
		Identity:    id,
		Previews:    a.previewsEnabled,
		KeepAwake:   o.KeepAwake,
	}, st, disc, ch, o.Log)
	ch.SetPreviews(a.previewsEnabled)
	ch.SetDiscardFiles(a.transfer.Discard)
	a.transfer.Register(srv)
	a.applyLogLevel(cfg.DetailedLog)
	return a, nil
}

// applyLogLevel pone el registro en Debug (detallado) o Info.
func (a *App) applyLogLevel(detailed bool) {
	if a.logLevel == nil {
		return
	}
	if detailed {
		a.logLevel.Set(slog.LevelDebug)
	} else {
		a.logLevel.Set(slog.LevelInfo)
	}
}

// SetDetailedLog activa o desactiva el registro detallado (ver
// Config.DetailedLog). Se aplica al momento, sin reiniciar.
func (a *App) SetDetailedLog(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.DetailedLog = enabled
	if err := a.cfg.Save(a.dir); err != nil {
		return err
	}
	a.log.Info("registro detallado", "on", enabled)
	a.applyLogLevel(enabled)
	return nil
}

// LogPath es la ruta de lanchat.log.
func (a *App) LogPath() string { return filepath.Join(a.dir, LogFileName) }

// Events entrega discovery.Event, chat.Event, transfer.Event y SelfChanged.
// Debe leerse hasta que se cierre.
func (a *App) Events() <-chan any { return a.events }

// Run funciona hasta que ctx se cancele; luego se despide de la red y cierra todo.
func (a *App) Run(ctx context.Context) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- a.srv.Serve() }()

	a.chat.Start()
	a.transfer.Start()
	var fwd sync.WaitGroup
	fwd.Add(2)
	go func() {
		defer fwd.Done()
		for ev := range a.chat.Events() {
			a.events <- ev
		}
	}()
	go func() {
		defer fwd.Done()
		for ev := range a.transfer.Events() {
			a.events <- ev
		}
	}()

	a.log.Debug("en marcha", "host", a.host, "http", a.srv.Port(), "udp", a.disc.LocalPort(),
		"redes", a.disc.Networks())
	discErr := make(chan error, 1)
	go func() { discErr <- a.disc.Run(ctx) }()
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		a.watchIdle(ctx)
	}()
	var gossipWG sync.WaitGroup
	gossipWG.Add(1)
	go func() {
		defer gossipWG.Done()
		a.gossipLoop(ctx, &gossipWG)
	}()
	for ev := range a.disc.Events() {
		a.log.Debug("equipo", "event", ev.Type, "peer", ev.Peer.ID, "host", ev.Peer.Hostname,
			"ip", ev.Peer.IP, "http", ev.Peer.HTTPPort, "protocol", ev.Peer.Protocol)
		a.onPeer(ev)
		a.syncPhoto(ctx, &gossipWG, ev.Peer)
		if ev.Type == discovery.PeerOnline {
			a.gossip(ctx, &gossipWG, ev.Peer)
		}
		a.events <- ev
	}
	discRunErr := <-discErr
	<-idleDone
	gossipWG.Wait()

	// Primero se cortan los envíos largos para que el servidor no los espere.
	a.transfer.Stop()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	shutdownErr := a.srv.Shutdown(sctx)
	a.chat.Close()
	a.transfer.Close()
	fwd.Wait()
	close(a.events)

	return errors.Join(discRunErr, shutdownErr, <-serveErr, a.store.Close())
}

func (a *App) onPeer(ev discovery.Event) {
	p := ev.Peer
	if err := a.store.UpsertPeer(context.Background(), store.Peer{
		ID: p.ID, Name: p.Name, Hostname: p.Hostname, IP: p.IP.String(), LastSeen: p.LastSeen,
		Fingerprint: p.Fingerprint, // solo se fija si aún no tenía (confianza en el primer uso)
	}); err != nil {
		a.log.Error("guardando contacto", "peer", p.ID, "err", err)
	}
	// Al actualizar, el otro equipo se reinicia y vuelve como PeerOnline: ahí
	// se le entrega lo que esperaba mientras era incompatible.
	switch {
	case !p.Compatible():
		a.chat.NotifyIncompatible(p)
	case ev.Type == discovery.PeerOnline:
		a.chat.Flush(p.ID)
	}
}

// Self describe a este equipo.
type Self struct {
	ID       string
	Name     string
	Hostname string
	Dir      string
	// Status y StatusText son los elegidos por el usuario.
	Status     string
	StatusText string
	// Idle: ahora se anuncia Ausente por inactividad.
	Idle            bool
	AutoAwayEnabled bool
	// ReadReceipts: se avisa a los demás cuando se leen sus mensajes.
	ReadReceipts bool
	// Previews: se generan, guardan y muestran miniaturas de las imágenes.
	Previews bool
	// HideOffline: la lista de contactos oculta a los desconectados.
	HideOffline bool
	// CollapsedGroups son los grupos plegados en la lista de contactos.
	CollapsedGroups []string
	// RecentEmoji son los últimos emojis usados, el más reciente primero.
	RecentEmoji []string
	// AutoUpdate: buscar versiones nuevas por cuenta propia.
	AutoUpdate bool
	// DetailedLog: lanchat.log anota los detalles para diagnosticar.
	DetailedLog bool
	// Fingerprint es la huella de la identidad TLS de este equipo.
	Fingerprint string
	// Photo identifica la foto de perfil (protocol.PhotoID; vacío = sin foto).
	Photo string
	// Language es el idioma elegido en Ajustes ("" = el del sistema) y Lang
	// el que se usa (i18n.Current).
	Language string
	Lang     string
}

func (a *App) Self() Self {
	a.mu.Lock()
	defer a.mu.Unlock()
	return Self{
		ID: a.cfg.ID, Name: a.cfg.Name, Hostname: a.host, Dir: a.dir,
		Status: a.cfg.Status, StatusText: a.cfg.StatusText,
		Idle: a.idle, AutoAwayEnabled: !a.cfg.DisableAutoAway,
		ReadReceipts:    !a.cfg.NoReadReceipts,
		Previews:        !a.cfg.NoPreviews,
		HideOffline:     a.cfg.HideOffline,
		CollapsedGroups: slices.Clone(a.cfg.CollapsedGroups),
		RecentEmoji:     slices.Clone(a.cfg.RecentEmoji),
		AutoUpdate:      !a.cfg.NoAutoUpdate,
		DetailedLog:     a.cfg.DetailedLog,
		Fingerprint:     a.identity.Fingerprint,
		Photo:           a.photos.get(a.cfg.ID),
		Language:        a.cfg.Language,
		Lang:            i18n.Current(),
	}
}

// Contact es un equipo conocido, conectado o no.
type Contact struct {
	ID       string
	Name     string
	Hostname string
	IP       string
	Alias    string
	// Group es el grupo local ("" = sin grupo).
	Group string
	// AppVersion y Protocol solo se conocen si el equipo se vio desde que
	// arrancó LanChat (Protocol 0 = no se sabe).
	AppVersion string
	Protocol   int
	Online     bool
	LastSeen   time.Time
	// Unread es la cantidad de mensajes suyos sin leer.
	Unread int
	// Last es el mensaje más reciente con él (Last.ID vacío si no hay ninguno).
	Last store.Message
	// Photo identifica su foto de perfil guardada (protocol.PhotoID; vacío =
	// sin foto). Se conserva aunque esté desconectado.
	Photo string
	// Fingerprint es la huella fijada (la que se verifica al conectar).
	Fingerprint string
	// AnnouncedFingerprint es la que anuncia ahora (vacía si no está en línea).
	AnnouncedFingerprint string
	// Status y StatusText: presencia anunciada (solo si está en línea).
	Status     string
	StatusText string
	// Removed: el usuario lo quitó de su lista (RemoveContact). Se sigue
	// entregando para mostrar su nombre en las salas.
	Removed bool
}

func contactFromStore(r store.Peer) Contact {
	return Contact{ID: r.ID, Name: r.Name, Hostname: r.Hostname, IP: r.IP, Alias: r.Alias, Group: r.Group,
		Fingerprint: r.Fingerprint, LastSeen: r.LastSeen, Removed: r.Removed}
}

// overlay reemplaza los datos guardados con los que el equipo anuncia ahora;
// el alias es local y se conserva.
func (c *Contact) overlay(p discovery.Peer) {
	c.ID, c.Name, c.Hostname, c.IP = p.ID, p.Name, p.Hostname, p.IP.String()
	c.AppVersion, c.Protocol, c.Online, c.LastSeen = p.AppVersion, p.Protocol, p.Online, p.LastSeen
	c.Status, c.StatusText, c.AnnouncedFingerprint = "", "", ""
	if p.Online {
		c.Status, c.StatusText, c.AnnouncedFingerprint = p.Status, p.StatusText, p.Fingerprint
	}
}

// IdentityChanged indica que el contacto anuncia una identidad distinta de
// la fijada: reinstaló LanChat o alguien intenta hacerse pasar por él. Hasta
// que el usuario confíe en la nueva (TrustIdentity) no se le envía nada.
func (c Contact) IdentityChanged() bool {
	return c.Fingerprint != "" && c.AnnouncedFingerprint != "" && c.Fingerprint != c.AnnouncedFingerprint
}

// Incompatible indica que el contacto usa otra versión del protocolo: no se
// le envía ni se le recibe nada hasta que uno de los dos actualice.
func (c Contact) Incompatible() bool { return c.Protocol != 0 && c.Protocol != protocol.Version }

// incompatibleError explica por qué no se le puede enviar nada al contacto.
func (c Contact) incompatibleError() error {
	if c.Protocol < protocol.Version {
		return i18n.E("app.peerTooOld", "name", c.DisplayName(), "url", version.Releases)
	}
	return i18n.E("app.peerTooNew", "name", c.DisplayName(), "url", version.Releases)
}

// DisplayName: alias local > nombre elegido por el otro > hostname > IP.
func (c Contact) DisplayName() string {
	return cmp.Or(c.Alias, c.Name, c.Hostname, c.IP, c.ID)
}

// Detail es "HOSTNAME · IP", siempre visible bajo el nombre.
func (c Contact) Detail() string {
	if c.Hostname == "" {
		return c.IP
	}
	return c.Hostname + " · " + c.IP
}

// Contacts devuelve los contactos: primero los conectados, luego por nombre.
func (a *App) Contacts(ctx context.Context) ([]Contact, error) {
	recs, err := a.store.Peers(ctx)
	if err != nil {
		return nil, err
	}
	unread, err := a.store.UnreadCounts(ctx)
	if err != nil {
		return nil, err
	}
	last, err := a.store.LastMessages(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]int, len(recs))
	out := make([]Contact, 0, len(recs))
	for _, r := range recs {
		byID[r.ID] = len(out)
		out = append(out, contactFromStore(r))
	}
	for _, p := range a.disc.Peers() {
		i, ok := byID[p.ID]
		if !ok {
			i = len(out)
			out = append(out, Contact{})
		}
		out[i].overlay(p)
	}
	for i := range out {
		out[i].Unread = unread[out[i].ID]
		out[i].Last = last[out[i].ID]
		out[i].Photo = a.photos.get(out[i].ID)
	}

	slices.SortStableFunc(out, func(x, y Contact) int {
		if x.Online != y.Online {
			if x.Online {
				return -1
			}
			return 1
		}
		return cmp.Compare(strings.ToLower(x.DisplayName()), strings.ToLower(y.DisplayName()))
	})
	return out, nil
}

// Contact busca un contacto por ID.
func (a *App) Contact(ctx context.Context, id string) (Contact, bool, error) {
	r, ok, err := a.store.Peer(ctx, id)
	if err != nil {
		return Contact{}, false, err
	}
	c := contactFromStore(r)
	if p, live := a.disc.Peer(id); live {
		c.overlay(p)
		ok = true
	}
	unread, err := a.store.UnreadCounts(ctx)
	if err != nil {
		return Contact{}, false, err
	}
	c.Unread = unread[id]
	c.Photo = a.photos.get(id)
	if c.Last, _, err = a.store.LastMessage(ctx, id); err != nil {
		return Contact{}, false, err
	}
	return c, ok, nil
}

// TotalUnread es la cantidad de mensajes sin leer de todos los contactos y salas.
func (a *App) TotalUnread(ctx context.Context) (int, error) {
	total := 0
	for _, count := range []func(context.Context) (map[string]int, error){a.store.UnreadCounts, a.store.RoomUnreadCounts} {
		unread, err := count(ctx)
		if err != nil {
			return 0, err
		}
		for _, n := range unread {
			total += n
		}
	}
	return total, nil
}

// MarkRead marca como leídos los mensajes de peerID; changed indica si había
// alguno sin leer.
func (a *App) MarkRead(ctx context.Context, peerID string) (changed bool, err error) {
	a.mu.Lock()
	receipts := !a.cfg.NoReadReceipts
	a.mu.Unlock()
	changed, err = a.store.MarkRead(ctx, peerID, receipts)
	if changed && receipts {
		a.chat.Flush(peerID) // envía el aviso de lectura ya
	}
	return changed, err
}

// SetReadReceipts activa o desactiva los avisos de lectura a los demás.
func (a *App) SetReadReceipts(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.NoReadReceipts = !enabled
	return a.cfg.Save(a.dir)
}

// SetHideOffline recuerda si la lista de contactos oculta a los desconectados.
func (a *App) SetHideOffline(hide bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.HideOffline = hide
	return a.cfg.Save(a.dir)
}

// SetAutoUpdate activa o desactiva la búsqueda automática de versiones nuevas.
func (a *App) SetAutoUpdate(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.NoAutoUpdate = !enabled
	return a.cfg.Save(a.dir)
}

// SetLanguage cambia el idioma de la interfaz ("" = el del sistema) y
// devuelve el que queda en uso.
func (a *App) SetLanguage(code string) (string, error) {
	if code != "" && !i18n.Supported(code) {
		return "", i18n.E("err.languageUnknown", "code", code)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.Language = code
	if err := a.cfg.Save(a.dir); err != nil {
		return "", err
	}
	lang := i18n.Resolve(code, a.sysLangs)
	i18n.SetCurrent(lang)
	return lang, nil
}

const (
	// maxCollapsedGroups y maxRecentEmoji acotan lo que la interfaz guarda
	// en la configuración.
	maxCollapsedGroups = 200
	maxRecentEmoji     = 32
	// maxEmojiBytes: un emoji compuesto (familia, bandera, tono de piel)
	// ocupa varios puntos de código.
	maxEmojiBytes = 64
)

// SetCollapsedGroups recuerda qué grupos están plegados en la lista de contactos.
func (a *App) SetCollapsedGroups(groups []string) error {
	if len(groups) > maxCollapsedGroups {
		return i18n.E("app.maxCollapsed", "max", maxCollapsedGroups)
	}
	for _, g := range groups {
		if err := protocol.ValidateName(g); err != nil {
			return err
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.CollapsedGroups = slices.Clone(groups)
	return a.cfg.Save(a.dir)
}

// SetRecentEmoji recuerda los últimos emojis usados (el más reciente primero).
func (a *App) SetRecentEmoji(list []string) error {
	if len(list) > maxRecentEmoji {
		return i18n.E("app.maxRecentEmoji", "max", maxRecentEmoji)
	}
	for _, e := range list {
		if e == "" || len(e) > maxEmojiBytes || !utf8.ValidString(e) ||
			strings.ContainsFunc(e, unicode.IsControl) {
			return i18n.E("app.badEmoji")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.RecentEmoji = slices.Clone(list)
	return a.cfg.Save(a.dir)
}

// SetPreviews activa o desactiva las miniaturas de las imágenes. Desactivadas,
// las ofertas nuevas no llevan ni guardan miniatura y las anteriores se
// conservan sin mostrarse (ClearThumbs las borra).
func (a *App) SetPreviews(enabled bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.NoPreviews = !enabled
	return a.cfg.Save(a.dir)
}

// ThumbsUsage dice cuántas miniaturas hay guardadas y cuánto ocupan.
func (a *App) ThumbsUsage(ctx context.Context) (count int, bytes int64, err error) {
	return a.store.ThumbsUsage(ctx)
}

// ClearThumbs borra todas las miniaturas guardadas y libera su espacio.
func (a *App) ClearThumbs(ctx context.Context) error {
	return a.store.ClearThumbs(ctx)
}

func (a *App) previewsEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.cfg.NoPreviews
}

// Send envía (o deja en cola) un mensaje para el contacto.
func (a *App) Send(ctx context.Context, peerID, body string) (store.Message, error) {
	if err := a.requireContact(ctx, peerID); err != nil {
		return store.Message{}, err
	}
	return a.chat.Send(ctx, peerID, body)
}

// History devuelve hasta limit mensajes anteriores al mensaje beforeID
// ("" = los últimos), en orden cronológico.
func (a *App) History(ctx context.Context, peerID, beforeID string, limit int) ([]store.Message, error) {
	return a.store.History(ctx, peerID, beforeID, limit)
}

// SetName cambia el nombre con el que los demás ven a este equipo.
func (a *App) SetName(name string) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.cfg.Name = name
	err = a.cfg.Save(a.dir)
	a.mu.Unlock()
	if err != nil {
		return err
	}
	a.disc.SetName(name)
	return nil
}

// SetGroup pone al contacto en un grupo local ("" lo saca de su grupo).
func (a *App) SetGroup(ctx context.Context, peerID, group string) error {
	group, err := cleanName(group)
	if err != nil {
		return err
	}
	return a.store.SetGroup(ctx, peerID, group)
}

// SetAlias pone (o quita, con "") el nombre local de un contacto.
func (a *App) SetAlias(ctx context.Context, peerID, alias string) error {
	alias, err := cleanName(alias)
	if err != nil {
		return err
	}
	return a.store.SetAlias(ctx, peerID, alias)
}

// ManualPeers devuelve los equipos de otras subredes configurados a mano.
func (a *App) ManualPeers() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.cfg.ManualPeers)
}

// SetManualPeers reemplaza los equipos manuales (se ignoran líneas vacías y
// repetidas), los aplica sin reiniciar y los guarda en config.json.
func (a *App) SetManualPeers(peers []string) error {
	var clean []string
	for _, p := range peers {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	if clean == nil {
		clean = []string{}
	}
	if err := a.disc.SetManualPeers(clean); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.ManualPeers = clean
	return a.cfg.Save(a.dir)
}

// NetworksChanged avisa que cambiaron las redes de este equipo (Options.LocalNets):
// se saluda de nuevo para que la red nueva lo vea de inmediato.
func (a *App) NetworksChanged() { a.disc.NetworksChanged() }

func cleanName(s string) (string, error) {
	s = strings.TrimSpace(s)
	return s, protocol.ValidateName(s)
}

// ---------- Archivos ----------

// OfferFiles ofrece archivos y carpetas (rutas locales) al contacto.
func (a *App) OfferFiles(ctx context.Context, peerID string, paths []string) (store.Message, error) {
	if err := a.requireContact(ctx, peerID); err != nil {
		return store.Message{}, err
	}
	items, err := transfer.ExpandPaths(paths)
	if err != nil {
		return store.Message{}, err
	}
	return a.transfer.Offer(ctx, peerID, items)
}

// Upload recibe archivos que no tienen ruta local (los arrastrados a la
// ventana): next devuelve el siguiente nombre, su subcarpeta ("" o
// "Proyecto/planos") y su contenido, o io.EOF al terminar. Se copian a una
// carpeta temporal y se ofrecen al contacto.
func (a *App) Upload(ctx context.Context, peerID string, next func() (name, dir string, r io.Reader, err error)) (store.Message, error) {
	if err := a.requireContact(ctx, peerID); err != nil {
		return store.Message{}, err
	}
	dir, err := a.transfer.NewStaging()
	if err != nil {
		return store.Message{}, err
	}
	var items []transfer.Item
	for {
		name, relDir, r, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err == nil && len(items) >= protocol.MaxOfferFiles {
			err = i18n.E("app.maxFiles", "max", protocol.MaxOfferFiles)
		}
		if err == nil {
			var p string
			p, err = a.transfer.SaveStaged(dir, relDir, name, r)
			items = append(items, transfer.Item{Path: p, Dir: relDir})
		}
		if err != nil {
			a.transfer.DiscardStaging(dir)
			return store.Message{}, err
		}
	}
	m, err := a.transfer.Offer(ctx, peerID, items)
	if err != nil {
		a.transfer.DiscardStaging(dir)
	}
	return m, err
}

// AcceptTransfer empieza (o reintenta) la descarga de una oferta recibida.
func (a *App) AcceptTransfer(ctx context.Context, id string) error {
	return a.AcceptTransferTo(ctx, id, "")
}

// AcceptTransferTo empieza la descarga de una oferta recibida en la carpeta
// dir (ruta absoluta; vacío = la carpeta de descargas).
func (a *App) AcceptTransferTo(ctx context.Context, id, dir string) error {
	if t, ok, err := a.store.Transfer(ctx, id); err == nil && ok {
		if err := a.requireContact(ctx, t.PeerID); err != nil {
			return err
		}
	}
	return a.transfer.AcceptTo(ctx, id, dir)
}
func (a *App) RejectTransfer(ctx context.Context, id string) error { return a.transfer.Reject(ctx, id) }
func (a *App) CancelTransfer(ctx context.Context, id string) error { return a.transfer.Cancel(ctx, id) }

func (a *App) Transfer(ctx context.Context, id string) (store.Transfer, bool, error) {
	return a.store.Transfer(ctx, id)
}

func (a *App) TransfersByID(ctx context.Context, ids []string) (map[string]store.Transfer, error) {
	return a.store.TransfersByID(ctx, ids)
}

// Thumb devuelve la miniatura JPEG de un archivo de una transferencia.
func (a *App) Thumb(ctx context.Context, id string, idx int) ([]byte, bool, error) {
	if !a.previewsEnabled() {
		return nil, false, nil
	}
	thumbs, err := a.store.Thumbs(ctx, id)
	if err != nil {
		return nil, false, err
	}
	b, ok := thumbs[idx]
	return b, ok, nil
}

// DownloadDir es la carpeta donde se guardan los archivos recibidos.
func (a *App) DownloadDir() string {
	return cmp.Or(a.configuredDownloadDir(), transfer.DefaultDownloadDir())
}

func (a *App) configuredDownloadDir() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.DownloadDir
}

// SetDownloadDir cambia la carpeta de descargas ("" = la predeterminada).
func (a *App) SetDownloadDir(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir != "" {
		if !filepath.IsAbs(dir) {
			return i18n.E("app.fullPath")
		}
		dir = filepath.Clean(dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return i18n.E("app.badFolder", "err", err)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cfg.DownloadDir = dir
	return a.cfg.Save(a.dir)
}

// requireContact falla si el contacto no existe o usa un protocolo
// incompatible (no se le puede enviar nada).
func (a *App) requireContact(ctx context.Context, peerID string) error {
	c, ok, err := a.Contact(ctx, peerID)
	switch {
	case err != nil:
		return err
	case !ok:
		return i18n.E("app.unknownContact", "id", peerID)
	case c.Incompatible():
		return c.incompatibleError()
	}
	return nil
}

// SetupDone indica si el usuario ya respondió las preguntas de la primera
// ejecución (p. ej. si LanChat debe iniciar con Windows).
func (a *App) SetupDone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.SetupDone
}

// MarkSetupDone anota en config.json que ya no hay que volver a preguntar.
func (a *App) MarkSetupDone() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg.SetupDone {
		return nil
	}
	a.cfg.SetupDone = true
	return a.cfg.Save(a.dir)
}

// ---------- Estado ----------

// SelfChanged es un evento: cambió algo de este equipo que la interfaz
// muestra (p. ej. pasó a Ausente por inactividad).
type SelfChanged struct{}

// SetStatus cambia el estado elegido (protocol.Status*) y su texto.
func (a *App) SetStatus(status, text string) error {
	if status != protocol.NormalizeStatus(status) {
		return i18n.E("app.unknownStatus", "status", status)
	}
	text = strings.TrimSpace(text)
	if err := protocol.ValidateStatusText(text); err != nil {
		return err
	}
	a.mu.Lock()
	a.cfg.Status, a.cfg.StatusText = status, text
	err := a.cfg.Save(a.dir)
	a.mu.Unlock()
	a.applyStatus()
	return err
}

// SetAutoAway activa o desactiva el paso a Ausente por inactividad.
func (a *App) SetAutoAway(enabled bool) error {
	a.mu.Lock()
	a.cfg.DisableAutoAway = !enabled
	if !enabled {
		a.idle = false
	}
	err := a.cfg.Save(a.dir)
	a.mu.Unlock()
	a.applyStatus()
	return err
}

// applyStatus anuncia el estado efectivo: el elegido, salvo que el usuario
// esté Disponible e inactivo, que se anuncia Ausente.
func (a *App) applyStatus() {
	a.mu.Lock()
	status, text := a.cfg.Status, a.cfg.StatusText
	if status == protocol.StatusAvailable && a.idle {
		status = protocol.StatusAway
	}
	a.mu.Unlock()
	a.disc.SetStatus(status, text)
}

// watchIdle revisa la inactividad hasta que ctx se cancele.
func (a *App) watchIdle(ctx context.Context) {
	if a.idleTime == nil {
		return
	}
	t := time.NewTicker(a.idleCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d, err := a.idleTime()
			if err != nil {
				continue
			}
			a.mu.Lock()
			idle := !a.cfg.DisableAutoAway && d >= autoAwayAfter
			changed := idle != a.idle
			a.idle = idle
			a.mu.Unlock()
			if changed {
				a.applyStatus()
				a.events <- SelfChanged{}
			}
		}
	}
}

// SendMany envía el mismo mensaje a varios contactos ("Mensaje a varios"):
// llega a cada uno como un mensaje propio, marcado como enviado a varios.
// Devuelve los mensajes que sí se pudieron guardar y un error por cada
// contacto que falló.
func (a *App) SendMany(ctx context.Context, peerIDs []string, body string) ([]store.Message, error) {
	if err := protocol.ValidateMessage(body); err != nil {
		return nil, err
	}
	var out []store.Message
	var errs []error
	seen := map[string]bool{}
	for _, id := range peerIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		m, err := a.sendBroadcast(ctx, id, body)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, m)
	}
	if len(seen) == 0 {
		return nil, i18n.E("app.pickContact")
	}
	return out, errors.Join(errs...)
}

func (a *App) sendBroadcast(ctx context.Context, peerID, body string) (store.Message, error) {
	if err := a.requireContact(ctx, peerID); err != nil {
		return store.Message{}, err
	}
	return a.chat.SendBroadcast(ctx, peerID, body)
}

// TrustIdentity acepta la identidad que anuncia ahora el contacto (p. ej.
// porque reinstaló LanChat) y reintenta los mensajes pendientes.
func (a *App) TrustIdentity(ctx context.Context, peerID string) error {
	p, ok := a.disc.Peer(peerID)
	if !ok || !p.Online || p.Fingerprint == "" {
		return i18n.E("app.trustOffline")
	}
	if err := a.store.SetFingerprint(ctx, peerID, p.Fingerprint); err != nil {
		return err
	}
	a.log.Info("identidad aceptada por el usuario", "peer", peerID, "huella", p.Fingerprint)
	a.chat.Flush(peerID)
	return nil
}
