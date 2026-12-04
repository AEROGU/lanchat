// Package transfer envía y recibe archivos ofrecidos por chat.
//
// Flujo:
//  1. El remitente ofrece archivos: se envía un mensaje de chat con la oferta
//     (nombres, tamaños y un token secreto). Nada se transfiere todavía.
//  2. El destinatario acepta y descarga cada archivo del remitente con
//     GET protocol.RouteFile (admite Range para reanudar desde un .part).
//  3. Al terminar cada archivo compara su SHA-256 con el que manda el
//     remitente al final (trailer) y lo confirma con RouteFileDone. Desde
//     ese momento el remitente responde 410 a cualquier otra descarga: para
//     recibirlo de nuevo hay que volver a enviarlo.
//
// Las ofertas caducan a las 24 h. Rechazar o cancelar se avisa al otro equipo
// con RouteTransferState (si no está conectado, lo descubrirá con un 410).
package transfer

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AEROGU/lanchat/internal/discovery"
	"github.com/AEROGU/lanchat/internal/i18n"
	"github.com/AEROGU/lanchat/internal/identity"
	"github.com/AEROGU/lanchat/internal/peer"
	"github.com/AEROGU/lanchat/internal/protocol"
	"github.com/AEROGU/lanchat/internal/store"
	"github.com/AEROGU/lanchat/internal/thumb"
)

const (
	// offerTTL es cuánto tiempo puede descargarse una oferta.
	offerTTL = 24 * time.Hour
	// maintenanceInterval: cada cuánto se marcan las ofertas caducadas.
	maintenanceInterval = time.Minute
	// progressInterval limita la frecuencia de los eventos de progreso.
	progressInterval = 250 * time.Millisecond
	// stallTimeout: una descarga sin datos durante este tiempo se da por caída.
	stallTimeout = 30 * time.Second
	// sendWriteTimeout: el remitente deja de enviar si el destinatario no
	// recibe nada en este tiempo (p. ej. se cortó la red sin cerrar la
	// conexión). Sin él la escritura queda bloqueada hasta que TCP se rinda
	// (minutos) y la descarga no puede reintentarse mientras tanto.
	sendWriteTimeout = 30 * time.Second
	// busyRetryAfter: segundos que el remitente pide esperar (Retry-After)
	// cuando todavía está cerrando un envío anterior del mismo archivo.
	busyRetryAfter = "2"
	// wakePoll: cada cuánto se mira si respondió al saludo (ver wakeWait).
	wakePoll = 250 * time.Millisecond
	// notifyTimeout limita los avisos cortos al otro equipo.
	notifyTimeout  = 10 * time.Second
	copyBufferSize = 256 << 10
	partSuffix     = ".lanchat-part"
	// downloadSubdir se crea dentro de Descargas.
	downloadSubdir = "LanChat"
	eventBuffer    = 256
	maxErrorBody   = 1 << 10
	// stopWait: cuánto se espera a que una transferencia cancelada suelte sus archivos.
	stopWait = 5 * time.Second
	// maxStoredError recorta el error que se guarda y se muestra.
	maxStoredError = 500
)

// wakeWait: cuánto se espera a que responda al saludo un remitente que dejó
// de anunciarse (un teléfono con la pantalla apagada) antes de probar su
// última dirección conocida. Variable para que las pruebas la acorten.
var wakeWait = 5 * time.Second

// defaultRetryDelays: esperas entre intentos de descargar un archivo cuando
// falla la red o el remitente no responde (unos 70 s en total): un teléfono
// con la pantalla apagada o que cambió de Wi-Fi suele volver en ese tiempo.
var defaultRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second}

// Directory dice dónde está cada equipo; lo implementa discovery.Service.
type Directory interface {
	Peer(id string) (discovery.Peer, bool)
	// Refresh saluda a todos para que respondan sin esperar a su próximo anuncio.
	Refresh()
}

// OfferSender envía la oferta como mensaje de chat; lo implementa chat.Service.
type OfferSender interface {
	SendOffer(ctx context.Context, peerID, body string, t store.Transfer, forwarded bool) (store.Message, error)
}

type Config struct {
	// StagingDir guarda copias de los archivos arrastrados a la ventana (el
	// navegador no da su ruta original). Se borran al terminar la oferta.
	StagingDir string
	// DownloadDir devuelve la carpeta elegida por el usuario ("" = Descargas\LanChat).
	DownloadDir func() string
	// Identity es la identidad TLS de este equipo para hablar con los demás.
	Identity *identity.Identity
	// Previews dice si se generan miniaturas de las imágenes (nil = sí).
	Previews func() bool
	// RetryDelays: esperas entre intentos de descarga (nil = defaultRetryDelays;
	// las pruebas las acortan).
	RetryDelays []time.Duration
	// KeepAwake, si no es nil, se llama con true cuando este equipo tiene
	// envíos que el otro puede empezar a descargar en cualquier momento, y
	// con false cuando ya no (Android mantiene despiertos la CPU y el Wi-Fi).
	KeepAwake func(on bool)
}

func (s *Service) previewsEnabled() bool { return s.cfg.Previews == nil || s.cfg.Previews() }

type EventType int

const (
	// TransferChanged: cambió el estado o algún archivo de la transferencia.
	TransferChanged EventType = iota
	// TransferProgress: avance de una descarga o envío en curso.
	TransferProgress
)

type Progress struct {
	ID    string
	Done  int64
	Total int64
	// Rate en bytes por segundo.
	Rate float64
}

type Event struct {
	Type     EventType
	Transfer store.Transfer // en TransferChanged
	Progress Progress       // en TransferProgress
}

type Service struct {
	cfg    Config
	store  *store.Store
	dir    Directory
	sender OfferSender
	client *http.Client
	log    *slog.Logger
	events chan Event

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// active son las descargas (entrantes) y envíos (salientes) en curso.
	active map[string]*activeOp
	// awake decide Config.KeepAwake (ver awake.go).
	awake awakeState
}

func New(cfg Config, st *store.Store, dir Directory, sender OfferSender, log *slog.Logger) *Service {
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{
		cfg:    cfg,
		store:  st,
		dir:    dir,
		sender: sender,
		client: peer.NewStreamClient(cfg.Identity),
		log:    log,
		events: make(chan Event, eventBuffer),
		ctx:    ctx,
		cancel: cancel,
		active: map[string]*activeOp{},
	}
}

// Register agrega las rutas de transferencia al servidor entre equipos.
func (s *Service) Register(srv *peer.Server) {
	srv.Handle("GET "+protocol.RouteFile, http.HandlerFunc(s.handleFile))
	srv.Handle("POST "+protocol.RouteFileDone, http.HandlerFunc(s.handleFileDone))
	srv.Handle("POST "+protocol.RouteTransferState, http.HandlerFunc(s.handleState))
}

// Events debe leerse hasta que se cierre (en Close).
func (s *Service) Events() <-chan Event { return s.events }

// Start pone al día las transferencias que quedaron a medias y lanza el
// mantenimiento periódico.
func (s *Service) Start() {
	ctx := s.ctx
	interrupted, err := s.store.TransfersInState(ctx, false, store.TransferDownloading)
	if err != nil {
		s.log.Error("buscando descargas interrumpidas", "err", err)
	}
	for _, t := range interrupted {
		s.setState(ctx, t.ID, store.TransferFailed, i18n.T("transfer.interrupted"))
	}
	if pending, err := s.store.TransfersInState(ctx, true, store.TransferOffered, store.TransferDownloading); err == nil {
		s.seedAwake(pending)
	}
	s.maintain()
	s.cleanOrphanStaging()
	s.goSafe(func() {
		tick := time.NewTicker(maintenanceInterval)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C:
				s.maintain()
			}
		}
	})
}

// Stop corta las descargas y envíos en curso. Llamarlo antes de apagar el
// servidor HTTP, para que este no espere a los envíos largos.
func (s *Service) Stop() { s.cancel() }

// Close espera a que terminen las tareas y cierra Events. Llamarlo después de
// apagar el servidor HTTP.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.updateAwakeLocked()
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	close(s.events)
}

// ---------- Remitente ----------

// Offer ofrece archivos a peerID (ver ExpandPaths para carpetas).
func (s *Service) Offer(ctx context.Context, peerID string, items []Item) (store.Message, error) {
	return s.offer(ctx, peerID, items, false)
}

// Forward reenvía a peerID archivos de otro envío, enviado o recibido. Los
// que solo existen como copia temporal de otra oferta (los arrastrados a la
// ventana) se copian otra vez: cada oferta borra sus copias al terminar.
func (s *Service) Forward(ctx context.Context, peerID string, items []Item) (store.Message, error) {
	items = slices.Clone(items)
	staging := ""
	discard := func() {
		if staging != "" {
			s.DiscardStaging(staging)
		}
	}
	for i, it := range items {
		if s.stagingRoot(it.Path) == "" {
			continue
		}
		var err error
		if staging == "" {
			if staging, err = s.NewStaging(); err != nil {
				return store.Message{}, err
			}
		}
		if items[i].Path, err = s.copyToStaging(staging, it); err != nil {
			discard()
			return store.Message{}, err
		}
	}
	m, err := s.offer(ctx, peerID, items, true)
	if err != nil {
		discard()
	}
	return m, err
}

// copyToStaging copia el archivo de it a la carpeta temporal dir.
func (s *Service) copyToStaging(dir string, it Item) (string, error) {
	f, err := os.Open(it.Path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return s.SaveStaged(dir, it.Dir, cmp.Or(it.Name, filepath.Base(it.Path)), f)
}

func (s *Service) offer(ctx context.Context, peerID string, items []Item, forwarded bool) (store.Message, error) {
	if len(items) == 0 {
		return store.Message{}, i18n.E("transfer.noFiles")
	}
	if len(items) > protocol.MaxOfferFiles {
		return store.Message{}, errTooManyFiles
	}
	t := store.Transfer{
		State:     store.TransferOffered,
		Token:     newToken(),
		ExpiresAt: time.Now().Add(offerTTL),
	}
	for i, it := range items {
		fi, err := os.Stat(it.Path)
		if err != nil {
			return store.Message{}, err
		}
		name := cmp.Or(it.Name, fi.Name())
		if !fi.Mode().IsRegular() {
			return store.Message{}, i18n.E("transfer.notFile", "name", name)
		}
		if err := errors.Join(protocol.ValidateFileName(name), protocol.ValidateRelDir(it.Dir)); err != nil {
			return store.Message{}, fmt.Errorf("%s: %w", name, err)
		}
		t.Files = append(t.Files, store.TransferFile{
			Index: i, Name: name, Size: fi.Size(), ModTime: fi.ModTime(), Path: it.Path, Dir: it.Dir,
		})
	}
	if s.previewsEnabled() {
		addThumbs(t.Files)
	}
	m, err := s.sender.SendOffer(ctx, peerID, OfferSummary(t.Files, t.TotalSize()), t, forwarded)
	if err == nil {
		s.awakeOffer(m.ID, time.Now())
	}
	return m, err
}

// NewStaging crea una carpeta temporal para los archivos arrastrados a la ventana.
func (s *Service) NewStaging() (string, error) {
	dir := filepath.Join(s.cfg.StagingDir, newToken()[:16])
	return dir, os.MkdirAll(dir, 0o700)
}

// SaveStaged copia un archivo arrastrado a la carpeta temporal dir, dentro de
// su subcarpeta relDir ("" o "Proyecto/planos").
func (s *Service) SaveStaged(dir, relDir, name string, r io.Reader) (string, error) {
	if err := errors.Join(protocol.ValidateFileName(name), protocol.ValidateRelDir(relDir)); err != nil {
		return "", err
	}
	target := filepath.Join(dir, filepath.FromSlash(relDir))
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", err
	}
	path, err := uniquePath(target, safeFileName(name))
	if err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.CopyBuffer(f, r, make([]byte, copyBufferSize)); err != nil {
		f.Close()
		return "", err
	}
	return path, f.Close()
}

// DiscardStaging borra una carpeta temporal que no llegó a ofrecerse.
func (s *Service) DiscardStaging(dir string) {
	if s.stagingRoot(dir) == filepath.Clean(dir) {
		os.RemoveAll(dir)
	}
}

// cleanStaging borra las copias temporales de una oferta que ya terminó.
func (s *Service) cleanStaging(t store.Transfer) {
	for _, f := range t.Files {
		if root := s.stagingRoot(f.Path); root != "" {
			os.RemoveAll(root)
		}
	}
}

// handleFile entrega un archivo ofrecido. Calcula el SHA-256 del archivo
// completo (también la parte que se salta al reanudar) y lo manda en el
// trailer protocol.HashTrailer.
func (s *Service) handleFile(w http.ResponseWriter, r *http.Request) {
	t, f, ok := s.authorizeFile(w, r)
	if !ok {
		return
	}
	file, err := os.Open(f.Path)
	if err != nil {
		http.Error(w, i18n.T("transfer.fileGone"), http.StatusConflict)
		return
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil || fi.Size() != f.Size || !fi.ModTime().Equal(f.ModTime) {
		http.Error(w, i18n.T("transfer.fileChanged"), http.StatusConflict)
		return
	}
	offset, err := parseRange(r.Header.Get("Range"), f.Size)
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel) // al cerrar LanChat
	defer stop()
	// Cancelar no interrumpe una escritura bloqueada en una conexión muerta:
	// vencer su plazo sí. Así un envío colgado suelta el archivo enseguida.
	rc := http.NewResponseController(w)
	stopDeadline := context.AfterFunc(ctx, func() { rc.SetWriteDeadline(time.Now()) })
	defer stopDeadline()
	// Una petición nueva del mismo archivo reemplaza a una que quedó colgada.
	s.stopActive(t.ID)
	op, ok := s.startActive(t.ID, cancel)
	if !ok {
		// La anterior aún no suelta el archivo: el destinatario reintentará.
		s.log.Debug("envío: el anterior sigue en curso", "transfer", t.ID, "file", f.Index, "remote", r.RemoteAddr)
		w.Header().Set("Retry-After", busyRetryAfter)
		http.Error(w, i18n.T("transfer.inProgress"), http.StatusServiceUnavailable)
		return
	}
	defer func() {
		file.Close() // antes de avisar que terminó: quien espera puede querer borrarlo
		s.endActive(t.ID, op)
	}()
	s.sendStarted()
	defer s.sendEnded()
	if t.State == store.TransferOffered {
		s.setState(r.Context(), t.ID, store.TransferDownloading, "")
	}
	start := time.Now()
	s.log.Debug("envío: empieza", "transfer", t.ID, "file", f.Index, "name", f.Name, "size", f.Size,
		"offset", offset, "remote", r.RemoteAddr)

	h := sha256.New()
	if _, err := io.CopyN(h, file, offset); err != nil {
		http.Error(w, i18n.T("transfer.readFailed"), http.StatusInternalServerError)
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", "application/octet-stream")
	hd.Set("Trailer", protocol.HashTrailer)
	status := http.StatusOK
	if offset > 0 {
		hd.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, f.Size-1, f.Size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)

	prog := s.newProgress(t, doneBefore(t, f.Index)+offset)
	src := &ctxReader{ctx: ctx, r: file}
	dst := io.MultiWriter(&deadlineWriter{ctx: ctx, w: w, rc: rc}, h, prog)
	n, err := io.CopyBuffer(dst, src, make([]byte, copyBufferSize))
	if err != nil {
		s.log.Debug("envío interrumpido", "transfer", t.ID, "file", f.Index, "sent", n,
			"took", time.Since(start).Round(time.Millisecond), "err", err, "cause", context.Cause(ctx))
		return
	}
	prog.flush()
	hd.Set(protocol.HashTrailer, hex.EncodeToString(h.Sum(nil)))
	s.log.Debug("envío: terminado", "transfer", t.ID, "file", f.Index, "sent", n,
		"took", time.Since(start).Round(time.Millisecond))
}

// deadlineWriter renueva el plazo de escritura antes de cada bloque: si el
// destinatario deja de recibir, la escritura falla en sendWriteTimeout en vez
// de quedar bloqueada.
type deadlineWriter struct {
	ctx context.Context
	w   io.Writer
	rc  *http.ResponseController
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	d.rc.SetWriteDeadline(time.Now().Add(sendWriteTimeout))
	if err := d.ctx.Err(); err != nil { // cancelado justo antes de renovar el plazo
		return 0, err
	}
	return d.w.Write(p)
}

// handleFileDone: el destinatario confirma que el archivo llegó íntegro.
func (s *Service) handleFileDone(w http.ResponseWriter, r *http.Request) {
	t, f, ok := s.authorizeFile(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if err := s.store.MarkFileDone(ctx, t.ID, f.Index, ""); err != nil {
		http.Error(w, i18n.T("err.internal"), http.StatusInternalServerError)
		return
	}
	t, _, err := s.store.Transfer(ctx, t.ID)
	if err != nil {
		http.Error(w, i18n.T("err.internal"), http.StatusInternalServerError)
		return
	}
	if allDone(t) {
		s.cleanStaging(t)
		s.setState(ctx, t.ID, store.TransferCompleted, "")
	} else {
		s.emitChanged(t)
	}
	w.WriteHeader(http.StatusNoContent)
}

// authorizeFile valida token, estado, caducidad e índice; si algo falla ya
// respondió al cliente.
func (s *Service) authorizeFile(w http.ResponseWriter, r *http.Request) (store.Transfer, store.TransferFile, bool) {
	t, ok := s.authorize(w, r, true)
	if !ok {
		return t, store.TransferFile{}, false
	}
	if t.State.Final() {
		http.Error(w, goneMessage(t.State), http.StatusGone)
		return t, store.TransferFile{}, false
	}
	if !time.Now().Before(t.ExpiresAt) {
		s.expire(r.Context(), t)
		http.Error(w, goneMessage(store.TransferExpired), http.StatusGone)
		return t, store.TransferFile{}, false
	}
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil || idx < 0 || idx >= len(t.Files) {
		http.Error(w, i18n.T("transfer.noSuchFile"), http.StatusNotFound)
		return t, store.TransferFile{}, false
	}
	f := t.Files[idx]
	if f.Done {
		http.Error(w, i18n.T("transfer.fileDownloaded"), http.StatusGone)
		return t, f, false
	}
	return t, f, true
}

// authorize busca la transferencia y comprueba el token. outgoingOnly limita
// a ofertas hechas por este equipo.
func (s *Service) authorize(w http.ResponseWriter, r *http.Request, outgoingOnly bool) (store.Transfer, bool) {
	t, ok, err := s.store.Transfer(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, i18n.T("err.internal"), http.StatusInternalServerError)
		return t, false
	}
	if !ok || (outgoingOnly && !t.Outgoing) {
		http.Error(w, i18n.T("transfer.offerGone"), http.StatusNotFound)
		return t, false
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(protocol.TokenHeader)), []byte(t.Token)) != 1 {
		http.Error(w, i18n.T("err.badToken"), http.StatusForbidden)
		return t, false
	}
	// Además del token, quien pide debe ser el otro equipo de la transferencia.
	if pinned, err := s.store.PinnedFingerprint(r.Context(), t.PeerID); err != nil || pinned != peer.ClientFingerprint(r) {
		http.Error(w, i18n.T("transfer.wrongIdentity"), http.StatusForbidden)
		return t, false
	}
	return t, true
}

func goneMessage(st store.TransferState) string {
	switch st {
	case store.TransferCompleted:
		return i18n.T("transfer.goneCompleted")
	case store.TransferCanceled:
		return i18n.T("transfer.goneCanceled")
	case store.TransferRejected:
		return i18n.T("transfer.goneRejected")
	}
	return i18n.T("transfer.expired")
}

// handleState recibe un rechazo o cancelación del otro equipo.
func (s *Service) handleState(w http.ResponseWriter, r *http.Request) {
	t, ok := s.authorize(w, r, false)
	if !ok {
		return
	}
	var req struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxErrorBody)).Decode(&req); err != nil {
		http.Error(w, i18n.T("err.badJSON"), http.StatusBadRequest)
		return
	}
	var st store.TransferState
	switch {
	case req.State == protocol.StateRejected && t.Outgoing:
		st = store.TransferRejected
	case req.State == protocol.StateCanceled:
		st = store.TransferCanceled
	default:
		http.Error(w, i18n.T("transfer.badState"), http.StatusBadRequest)
		return
	}
	if !t.State.Final() {
		s.stopActive(t.ID)
		s.discardLocal(t)
		s.setState(r.Context(), t.ID, st, "")
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- Destinatario ----------

// Accept empieza (o reintenta) la descarga de una oferta recibida en la
// carpeta de descargas.
func (s *Service) Accept(ctx context.Context, id string) error { return s.AcceptTo(ctx, id, "") }

// AcceptTo empieza la descarga de una oferta recibida en la carpeta dir
// (ruta absoluta; vacío = la carpeta de descargas). Un reintento sigue en la
// carpeta donde empezó, donde quedaron los archivos a medias.
func (s *Service) AcceptTo(ctx context.Context, id, dir string) error {
	t, err := s.incoming(ctx, id)
	if err != nil {
		return err
	}
	if t.State != store.TransferOffered && t.State != store.TransferFailed {
		return i18n.E("transfer.offerIs", "state", stateText(t.State))
	}
	if !time.Now().Before(t.ExpiresAt) {
		s.setState(ctx, id, store.TransferExpired, "")
		return i18n.E("transfer.expired")
	}
	switch {
	case dir != "" && !filepath.IsAbs(dir):
		return i18n.E("transfer.badDir", "dir", dir)
	case dir != "" && t.Dir != "" && filepath.Clean(dir) != filepath.Clean(t.Dir):
		return i18n.E("transfer.startedElsewhere", "dir", t.Dir)
	case t.Dir != "":
		dir = t.Dir
	case dir == "":
		if dir, err = s.downloadDir(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return i18n.E("transfer.mkdirFailed", "dir", dir, "err", err)
	}
	if free := freeSpace(dir); free >= 0 && free < remaining(t, dir) {
		return i18n.E("transfer.noSpace", "dir", dir, "missing", humanSize(remaining(t, dir)-free))
	}

	dctx, cancel := context.WithCancel(s.ctx)
	op, ok := s.startActive(id, cancel)
	if !ok {
		cancel()
		return i18n.E("transfer.alreadyDownloading")
	}
	if err := s.prepareDirs(ctx, &t, dir); err != nil {
		s.endActive(id, op)
		cancel()
		return err
	}
	s.setState(ctx, id, store.TransferDownloading, "")
	s.goSafe(func() {
		defer s.endActive(id, op)
		defer cancel()
		s.download(dctx, t)
	})
	return nil
}

// Reject rechaza una oferta recibida y avisa al remitente.
func (s *Service) Reject(ctx context.Context, id string) error {
	t, err := s.incoming(ctx, id)
	if err != nil {
		return err
	}
	if t.State != store.TransferOffered && t.State != store.TransferFailed {
		return i18n.E("transfer.offerIs", "state", stateText(t.State))
	}
	s.discardLocal(t)
	s.setState(ctx, id, store.TransferRejected, "")
	s.notifyState(t, protocol.StateRejected)
	return nil
}

// Cancel cancela una transferencia (enviada o recibida) y avisa al otro equipo.
func (s *Service) Cancel(ctx context.Context, id string) error {
	t, ok, err := s.store.Transfer(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return i18n.E("transfer.noSuchTransfer")
	}
	if t.State.Final() {
		return i18n.E("transfer.transferIs", "state", stateText(t.State))
	}
	s.stopActive(id)
	s.discardLocal(t)
	s.setState(ctx, id, store.TransferCanceled, "")
	s.notifyState(t, protocol.StateCanceled)
	return nil
}

// Discard detiene la transferencia si está en curso y borra lo que dejó en
// este equipo (archivos a medias o copias preparadas para enviar), sin avisar
// al otro equipo: se usa antes de eliminar su mensaje para todos. Los
// archivos ya descargados se conservan.
func (s *Service) Discard(ctx context.Context, id string) {
	t, ok, err := s.store.Transfer(ctx, id)
	if err != nil || !ok {
		return
	}
	s.stopActive(id)
	s.discardLocal(t)
}

// CancelAll cancela las transferencias sin terminar con peerID ("" = con
// todos), avisando al otro equipo; se usa antes de borrar conversaciones.
func (s *Service) CancelAll(ctx context.Context, peerID string) error {
	var errs []error
	for _, outgoing := range []bool{true, false} {
		ts, err := s.store.TransfersInState(ctx, outgoing,
			store.TransferOffered, store.TransferDownloading, store.TransferFailed)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if peerID == "" || t.PeerID == peerID {
				errs = append(errs, s.Cancel(ctx, t.ID))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) incoming(ctx context.Context, id string) (store.Transfer, error) {
	t, ok, err := s.store.Transfer(ctx, id)
	if err != nil {
		return t, err
	}
	if !ok || t.Outgoing {
		return t, i18n.E("transfer.noSuchOffer")
	}
	return t, nil
}

func (s *Service) downloadDir() (string, error) {
	if d := cmp.Or(s.cfg.DownloadDir(), DefaultDownloadDir()); d != "" {
		return d, nil
	}
	return "", i18n.E("transfer.noDownloads")
}

// DefaultDownloadDir es la carpeta que se usa si el usuario no eligió otra
// ("" si no se encuentra la carpeta Descargas).
func DefaultDownloadDir() string {
	d, err := defaultDownloadDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, downloadSubdir)
}

// goneError: el remitente ya no ofrece el archivo (410/404).
type goneError struct {
	status int
	msg    string
}

func (e goneError) Error() string { return e.msg }

var errStalled = i18n.E("transfer.stalled")

func (s *Service) download(ctx context.Context, t store.Transfer) {
	prog := s.newProgress(t, 0)
	thumbs := 0 // miniaturas que ya hay (las manda el remitente)
	for _, f := range t.Files {
		if f.HasThumb {
			thumbs++
		}
	}
	s.log.Debug("descarga: empieza", "transfer", t.ID, "peer", t.PeerID, "files", len(t.Files),
		"size", t.TotalSize(), "dir", t.Dir)
	for _, f := range t.Files {
		if f.Done {
			prog.add(f.Size)
			continue
		}
		path, err := s.downloadWithRetry(ctx, t, f, prog)
		if err != nil {
			if ctx.Err() != nil {
				s.log.Debug("descarga: detenida", "transfer", t.ID, "file", f.Index, "cause", context.Cause(ctx))
				return // cancelada por el usuario o al cerrar LanChat
			}
			s.log.Debug("descarga: falló", "transfer", t.ID, "file", f.Index, "name", f.Name, "err", err)
			s.fail(t, err)
			return
		}
		if err := s.store.MarkFileDone(s.ctx, t.ID, f.Index, path); err != nil {
			s.fail(t, err)
			return
		}
		// Si el remitente no mandó miniatura (versión anterior), se genera aquí.
		if !f.HasThumb && thumbs < thumb.MaxPerOffer && thumb.Supported(f.Name) && s.previewsEnabled() {
			if b := safeThumb(path); b != nil && s.store.SetThumb(s.ctx, t.ID, f.Index, b) == nil {
				thumbs++
			}
		}
		s.notify(t, protocol.PathFileDone(t.ID, f.Index), nil)
		if tr, ok, err := s.store.Transfer(s.ctx, t.ID); err == nil && ok {
			s.emitChanged(tr)
		}
	}
	prog.flush()
	s.log.Debug("descarga: completa", "transfer", t.ID)
	s.setState(s.ctx, t.ID, store.TransferCompleted, "")
}

// transientError es un fallo que puede arreglarse solo (la red, un remitente
// dormido u ocupado): la descarga se reintenta. connect: ni siquiera se
// conectó, así que conviene probar otra dirección del remitente.
type transientError struct {
	err     error
	connect bool
}

func (e transientError) Error() string { return e.err.Error() }
func (e transientError) Unwrap() error { return e.err }

func transient(err error) error { return transientError{err: err} }

func isTransient(err error) bool {
	var te transientError
	return errors.As(err, &te)
}

func isConnectError(err error) bool {
	var te transientError
	return errors.As(err, &te) && te.connect
}

func (s *Service) retryDelays() []time.Duration {
	if s.cfg.RetryDelays != nil {
		return s.cfg.RetryDelays
	}
	return defaultRetryDelays
}

// downloadWithRetry descarga un archivo y, si falla por algo pasajero, lo
// reintenta (reanudando desde el .part) con esperas cada vez más largas.
func (s *Service) downloadWithRetry(ctx context.Context, t store.Transfer, f store.TransferFile, prog *progress) (string, error) {
	delays := s.retryDelays()
	for attempt := 0; ; attempt++ {
		path, err := s.downloadAttempt(ctx, t, f, prog, attempt+1)
		if err == nil || ctx.Err() != nil || !isTransient(err) || attempt >= len(delays) {
			return path, err
		}
		s.log.Debug("descarga: se reintentará", "transfer", t.ID, "file", f.Index,
			"attempt", attempt+1, "wait", delays[attempt], "err", err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
}

// downloadAttempt prueba las direcciones conocidas del remitente: si una no
// conecta, pasa a la siguiente.
func (s *Service) downloadAttempt(ctx context.Context, t store.Transfer, f store.TransferFile, prog *progress, attempt int) (string, error) {
	addrs, err := s.senderAddrs(ctx, t.PeerID)
	if err != nil {
		return "", err
	}
	var path string
	for _, addr := range addrs {
		start := time.Now()
		path, err = s.downloadFile(ctx, addr, t, f, prog)
		s.log.Debug("descarga: intento", "transfer", t.ID, "file", f.Index, "name", f.Name, "size", f.Size,
			"attempt", attempt, "addr", addr, "took", time.Since(start).Round(time.Millisecond), "err", err)
		if err == nil || !isConnectError(err) {
			break
		}
	}
	return path, err
}

// senderAddrs da las direcciones donde probar al remitente, la más probable
// primero. Si el descubrimiento no lo ve conectado, antes lo saluda y espera
// un poco a que responda: un teléfono con la pantalla apagada deja de
// anunciarse pero suele contestar, y sus mensajes llegan aunque no se anuncie.
func (s *Service) senderAddrs(ctx context.Context, peerID string) ([]netip.AddrPort, error) {
	p, known := s.dir.Peer(peerID)
	if !known || !p.Online {
		s.log.Debug("descarga: el remitente no se anuncia; se le saluda", "peer", peerID,
			"known", known, "lastSeen", p.LastSeen, "ip", p.IP)
		s.dir.Refresh()
		p, known = s.waitOnline(ctx, peerID)
	}
	if known && !p.Compatible() {
		return nil, i18n.E("transfer.senderIncompatible")
	}
	sp, inStore, err := s.store.Peer(ctx, peerID)
	if err != nil {
		return nil, err
	}
	addrs := candidateAddrs(p, known, sp, inStore)
	s.log.Debug("descarga: direcciones del remitente", "peer", peerID, "online", p.Online,
		"announced", p.IP, "lastSeen", p.LastSeen, "lastContact", sp.IP, "lastContactAt", sp.LastSeen, "addrs", addrs)
	if len(addrs) == 0 {
		return nil, transient(i18n.E("transfer.senderOffline"))
	}
	return addrs, nil
}

// waitOnline espera hasta wakeWait a que el equipo vuelva a anunciarse y
// devuelve lo último que se sabe de él.
func (s *Service) waitOnline(ctx context.Context, peerID string) (discovery.Peer, bool) {
	deadline := time.Now().Add(wakeWait)
	for {
		p, ok := s.dir.Peer(peerID)
		if (ok && p.Online) || !time.Now().Before(deadline) {
			return p, ok
		}
		select {
		case <-ctx.Done():
			return p, ok
		case <-time.After(wakePoll):
		}
	}
}

// candidateAddrs combina la dirección que anuncia el equipo (descubrimiento)
// con la última desde la que nos habló (sp.IP, p. ej. al llegar su oferta):
// si cambió de IP y aún no se anunció, la segunda es la buena. Va primero la
// más reciente. Sin anuncio no se sabe su puerto: se usa el predeterminado.
func candidateAddrs(p discovery.Peer, known bool, sp store.Peer, inStore bool) []netip.AddrPort {
	port := uint16(protocol.DefaultHTTPPort)
	var announced, contact netip.AddrPort
	if known && p.IP.IsValid() && p.HTTPPort > 0 {
		announced = p.HTTPAddr()
		port = uint16(p.HTTPPort)
	}
	if inStore {
		if ip, err := netip.ParseAddr(sp.IP); err == nil {
			contact = netip.AddrPortFrom(ip.Unmap(), port)
		}
	}
	switch {
	case !announced.IsValid() && !contact.IsValid():
		return nil
	case !announced.IsValid():
		return []netip.AddrPort{contact}
	case !contact.IsValid() || contact == announced:
		return []netip.AddrPort{announced}
	case sp.LastSeen.After(p.LastSeen):
		return []netip.AddrPort{contact, announced}
	}
	return []netip.AddrPort{announced, contact}
}

func (s *Service) fail(t store.Transfer, err error) {
	// Si el remitente canceló, su aviso pudo llegar antes que este error.
	if cur, ok, _ := s.store.Transfer(s.ctx, t.ID); ok && cur.State.Final() {
		return
	}
	var gone goneError
	if errors.As(err, &gone) {
		st := store.TransferExpired
		if strings.Contains(gone.msg, "cancel") {
			st = store.TransferCanceled
		}
		s.discardLocal(t)
		s.setState(s.ctx, t.ID, st, gone.msg)
		return
	}
	msg := err.Error()
	if len(msg) > maxStoredError {
		msg = truncateUTF8(msg, maxStoredError)
	}
	s.setState(s.ctx, t.ID, store.TransferFailed, msg)
}

func partPath(t store.Transfer, f store.TransferFile) string {
	idPrefix := t.ID
	if len(idPrefix) > 8 {
		idPrefix = idPrefix[:8]
	}
	name := truncateName(safeFileName(f.Name), maxSavedNameBytes-len(partSuffix)-12)
	return filepath.Join(fileDir(t, f), fmt.Sprintf("%s.%s-%d%s", name, idPrefix, f.Index, partSuffix))
}

// downloadFile descarga un archivo de addr a su .part (reanudando si existe),
// verifica tamaño y SHA-256, y lo renombra a su nombre final sin pisar otros
// archivos. Los fallos pasajeros vuelven como transientError.
func (s *Service) downloadFile(ctx context.Context, addr netip.AddrPort, t store.Transfer, f store.TransferFile, prog *progress) (_ string, err error) {
	// Lo que se sumó al progreso se descuenta si falla: el reintento lo vuelve a sumar.
	var counted int64
	defer func() {
		if err != nil && counted != 0 {
			prog.add(-counted)
		}
	}()
	if err := os.MkdirAll(fileDir(t, f), 0o700); err != nil {
		return "", err
	}
	part := partPath(t, f)
	out, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer out.Close()

	offset, err := out.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	if offset > f.Size {
		if err := out.Truncate(0); err != nil {
			return "", err
		}
		offset = 0
	}
	h := sha256.New()
	if offset > 0 {
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.CopyN(h, out, offset); err != nil {
			return "", err
		}
	}

	fctx, fcancel := context.WithCancelCause(ctx)
	defer fcancel(nil)
	pctx, err := peer.ContextFor(fctx, s.store, t.PeerID)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(pctx, http.MethodGet,
		"https://"+addr.String()+protocol.PathFile(t.ID, f.Index), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set(protocol.TokenHeader, t.Token)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// Incluye no recibir respuesta a tiempo: el remitente puede estar
		// dormido o con otra IP.
		return "", transientError{err: i18n.E("transfer.connectFailed", "err", err), connect: true}
	}
	defer resp.Body.Close()
	s.log.Debug("descarga: respuesta", "transfer", t.ID, "file", f.Index, "addr", addr,
		"status", resp.StatusCode, "offset", offset)

	switch resp.StatusCode {
	case http.StatusOK:
		if offset > 0 { // el remitente no reanudó: se empieza de cero
			if err := out.Truncate(0); err != nil {
				return "", err
			}
			offset = 0
			h.Reset()
		}
	case http.StatusPartialContent:
		if start, ok := contentRangeStart(resp.Header.Get("Content-Range")); !ok || start != offset {
			return "", i18n.E("transfer.badRange")
		}
	case http.StatusGone, http.StatusNotFound:
		return "", goneError{resp.StatusCode, readError(resp)}
	default:
		err := i18n.E("transfer.senderSaid", "msg", readError(resp))
		// Ocupado (p. ej. aún cierra un envío anterior del mismo archivo).
		if resp.StatusCode == http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "" {
			return "", transient(err)
		}
		return "", err
	}
	if _, err := out.Seek(offset, io.SeekStart); err != nil {
		return "", err
	}
	prog.add(offset)
	counted = offset

	stall := time.AfterFunc(stallTimeout, func() { fcancel(errStalled) })
	defer stall.Stop()
	body := &activityReader{r: resp.Body, onRead: func() { stall.Reset(stallTimeout) }}
	n, err := io.CopyBuffer(io.MultiWriter(out, h, prog), body, make([]byte, copyBufferSize))
	counted += n
	if err != nil {
		if errors.Is(context.Cause(fctx), errStalled) {
			return "", transient(errStalled)
		}
		return "", transient(i18n.E("transfer.cut", "err", err))
	}
	if offset+n != f.Size {
		return "", transient(i18n.E("transfer.short", "got", humanSize(offset+n), "size", humanSize(f.Size)))
	}
	if want := resp.Trailer.Get(protocol.HashTrailer); !strings.EqualFold(want, hex.EncodeToString(h.Sum(nil))) {
		out.Close()
		os.Remove(part)
		return "", i18n.E("transfer.corrupt")
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	final, err := uniquePath(fileDir(t, f), safeFileName(f.Name))
	if err != nil {
		return "", err
	}
	if err := os.Rename(part, final); err != nil {
		return "", err
	}
	if err := markFromNetwork(final); err != nil {
		s.log.Debug("marcando archivo descargado", "path", final, "err", err)
	}
	return final, nil
}

// discardLocal borra lo que dejó una transferencia que no terminará: los
// .part del destinatario o las copias temporales del remitente.
func (s *Service) discardLocal(t store.Transfer) {
	if t.Outgoing {
		s.cleanStaging(t)
		return
	}
	if t.Dir == "" {
		return
	}
	for _, f := range t.Files {
		if !f.Done {
			os.Remove(partPath(t, f))
		}
	}
}

// remaining estima cuántos bytes faltan por descargar.
func remaining(t store.Transfer, dir string) int64 {
	var n int64
	for _, f := range t.Files {
		if f.Done {
			continue
		}
		n += f.Size
		t.Dir = dir
		if fi, err := os.Stat(partPath(t, f)); err == nil {
			n -= min(fi.Size(), f.Size)
		}
	}
	return n
}

// ---------- Avisos al otro equipo ----------

func (s *Service) notifyState(t store.Transfer, state string) {
	body, _ := json.Marshal(map[string]string{"state": state})
	s.goSafe(func() { s.notify(t, protocol.PathTransferState(t.ID), body) })
}

// notify hace un POST corto al otro equipo, en la dirección que anuncia o en
// la última desde la que habló (aunque no se esté anunciando: un teléfono con
// la pantalla apagada suele responder igual). Si no contesta, el aviso se
// pierde (lo descubrirá con un 410 o al caducar la oferta).
func (s *Service) notify(t store.Transfer, path string, body []byte) {
	p, known := s.dir.Peer(t.PeerID)
	if known && !p.Compatible() {
		return
	}
	sp, inStore, err := s.store.Peer(s.ctx, t.PeerID)
	if err != nil {
		return
	}
	if body == nil {
		body = []byte("{}")
	}
	for _, addr := range candidateAddrs(p, known, sp, inStore) {
		err := s.post(t, addr, path, body)
		s.log.Debug("avisando al otro equipo", "transfer", t.ID, "path", path, "addr", addr, "err", err)
		if err == nil {
			return
		}
	}
}

func (s *Service) post(t store.Transfer, addr netip.AddrPort, path string, body []byte) error {
	ctx, cancel := context.WithTimeout(s.ctx, notifyTimeout)
	defer cancel()
	pctx, err := peer.ContextFor(ctx, s.store, t.PeerID)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(pctx, http.MethodPost, "https://"+addr.String()+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(protocol.TokenHeader, t.Token)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

// ---------- Mantenimiento ----------

// maintain marca como caducadas las ofertas vencidas.
func (s *Service) maintain() {
	s.pruneAwake()
	for _, outgoing := range []bool{true, false} {
		ts, err := s.store.TransfersInState(s.ctx, outgoing,
			store.TransferOffered, store.TransferDownloading, store.TransferFailed)
		if err != nil {
			if s.ctx.Err() == nil {
				s.log.Error("revisando caducidad", "err", err)
			}
			return
		}
		now := time.Now()
		for _, t := range ts {
			if !now.Before(t.ExpiresAt) && !s.isActive(t.ID) {
				s.expire(s.ctx, t)
			}
		}
	}
}

func (s *Service) expire(ctx context.Context, t store.Transfer) {
	s.discardLocal(t)
	s.setState(ctx, t.ID, store.TransferExpired, "")
}

// cleanOrphanStaging borra copias temporales que no pertenecen a ninguna
// oferta activa (p. ej. si LanChat se cerró mientras se copiaban).
func (s *Service) cleanOrphanStaging() {
	entries, err := os.ReadDir(s.cfg.StagingDir)
	if err != nil {
		return
	}
	ts, err := s.store.TransfersInState(s.ctx, true, store.TransferOffered, store.TransferDownloading)
	if err != nil {
		return
	}
	used := map[string]bool{}
	for _, t := range ts {
		for _, f := range t.Files {
			if root := s.stagingRoot(f.Path); root != "" {
				used[root] = true
			}
		}
	}
	for _, e := range entries {
		dir := filepath.Join(s.cfg.StagingDir, e.Name())
		if e.IsDir() && !used[dir] {
			os.RemoveAll(dir)
		}
	}
}

// ---------- Estado y eventos ----------

func (s *Service) setState(ctx context.Context, id string, st store.TransferState, errMsg string) {
	if err := s.store.SetTransferState(ctx, id, st, errMsg); err != nil {
		if s.ctx.Err() == nil {
			s.log.Error("guardando estado de transferencia", "id", id, "err", err)
		}
		return
	}
	s.log.Debug("transferencia: estado", "id", id, "state", st, "err", errMsg)
	if t, ok, err := s.store.Transfer(ctx, id); err == nil && ok {
		if t.Outgoing && t.State.Final() {
			s.awakeForget(id)
		}
		s.emitChanged(t)
	}
}

func (s *Service) emitChanged(t store.Transfer) { s.emit(Event{Type: TransferChanged, Transfer: t}) }

func (s *Service) emit(ev Event) {
	select {
	case s.events <- ev:
	case <-s.ctx.Done():
	}
}

func (s *Service) goSafe(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

// activeOp es una descarga o un envío en curso.
type activeOp struct {
	cancel context.CancelFunc
	done   chan struct{} // se cierra al terminar
}

// startActive registra una operación; devuelve false si ya había una para id.
func (s *Service) startActive(id string, cancel context.CancelFunc) (*activeOp, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.active[id]; busy {
		return nil, false
	}
	op := &activeOp{cancel: cancel, done: make(chan struct{})}
	s.active[id] = op
	return op, true
}

func (s *Service) endActive(id string, op *activeOp) {
	s.mu.Lock()
	if s.active[id] == op {
		delete(s.active, id)
	}
	s.mu.Unlock()
	close(op.done)
}

func (s *Service) isActive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.active[id]
	return ok
}

// stopActive corta la operación en curso de id y espera a que termine: en
// Windows un archivo abierto no se puede borrar.
func (s *Service) stopActive(id string) {
	s.mu.Lock()
	op := s.active[id]
	s.mu.Unlock()
	if op == nil {
		return
	}
	op.cancel()
	select {
	case <-op.done:
	case <-time.After(stopWait):
		s.log.Warn("la transferencia tardó en detenerse", "id", id)
	}
}

// ---------- Utilidades ----------

func newToken() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func allDone(t store.Transfer) bool {
	for _, f := range t.Files {
		if !f.Done {
			return false
		}
	}
	return true
}

// doneBefore suma los archivos ya terminados antes de idx (para el progreso).
func doneBefore(t store.Transfer, idx int) int64 {
	var n int64
	for _, f := range t.Files {
		if f.Done && f.Index != idx {
			n += f.Size
		}
	}
	return n
}

func stateText(st store.TransferState) string {
	switch st {
	case store.TransferOffered:
		return i18n.T("transfer.stateOffered")
	case store.TransferDownloading:
		return i18n.T("transfer.stateDownloading")
	case store.TransferCompleted:
		return i18n.T("transfer.stateCompleted")
	case store.TransferRejected:
		return i18n.T("transfer.stateRejected")
	case store.TransferCanceled:
		return i18n.T("transfer.stateCanceled")
	case store.TransferExpired:
		return i18n.T("transfer.stateExpired")
	case store.TransferFailed:
		return i18n.T("transfer.stateFailed")
	}
	return st.String()
}

// parseRange interpreta "bytes=N-" (la única forma que usa LanChat).
func parseRange(h string, size int64) (int64, error) {
	if h == "" {
		return 0, nil
	}
	spec, ok := strings.CutPrefix(h, "bytes=")
	start, rest, _ := strings.Cut(spec, "-")
	n, err := strconv.ParseInt(start, 10, 64)
	if !ok || rest != "" || err != nil || n < 0 || n > size {
		return 0, i18n.E("transfer.rangeUnsupported", "range", h)
	}
	return n, nil
}

func contentRangeStart(h string) (int64, bool) {
	spec, ok := strings.CutPrefix(h, "bytes ")
	start, _, found := strings.Cut(spec, "-")
	n, err := strconv.ParseInt(start, 10, 64)
	return n, ok && found && err == nil
}

func readError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	if msg := strings.TrimSpace(string(b)); msg != "" {
		return msg
	}
	return resp.Status
}

// ctxReader deja de leer cuando se cancela ctx.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// activityReader avisa cada vez que llegan datos (para detectar descargas trabadas).
type activityReader struct {
	r      io.Reader
	onRead func()
}

func (a *activityReader) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if n > 0 {
		a.onRead()
	}
	return n, err
}
