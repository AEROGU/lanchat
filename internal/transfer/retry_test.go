package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AEROGU/lanchat/internal/discovery"
	"github.com/AEROGU/lanchat/internal/identity"
	"github.com/AEROGU/lanchat/internal/peer"
	"github.com/AEROGU/lanchat/internal/protocol"
	"github.com/AEROGU/lanchat/internal/store"
	"github.com/AEROGU/lanchat/internal/testutil"
)

// fakeDir hace de descubrimiento: next decide qué se sabe del equipo en cada consulta.
type fakeDir struct {
	mu        sync.Mutex
	calls     int
	refreshed int
	next      func(call int) (discovery.Peer, bool)
}

func (d *fakeDir) Peer(string) (discovery.Peer, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.next(d.calls)
}

func (d *fakeDir) Refresh() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refreshed++
}

// tnode es un equipo con su base, su identidad, su servidor y el servicio.
type tnode struct {
	id    string
	st    *store.Store
	idn   *identity.Identity
	srv   *peer.Server
	svc   *Service
	dir   *fakeDir
	dl    string
	other *tnode // a quién le llegan sus ofertas

	mu    sync.Mutex
	awake []bool // llamadas a KeepAwake
}

func newTNode(t *testing.T, id string) *tnode {
	t.Helper()
	d := testutil.TempDir(t)
	st, err := store.Open(filepath.Join(d, "lanchat.db"))
	if err != nil {
		t.Fatal(err)
	}
	idn, err := identity.Load(d, id)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := peer.Listen("127.0.0.1:0", idn)
	if err != nil {
		t.Fatal(err)
	}
	n := &tnode{id: id, st: st, idn: idn, srv: srv, dir: &fakeDir{}, dl: filepath.Join(d, "Descargas")}
	n.svc = New(Config{
		StagingDir:  filepath.Join(d, "outbox"),
		DownloadDir: func() string { return n.dl },
		Identity:    idn,
		RetryDelays: []time.Duration{20 * time.Millisecond, 20 * time.Millisecond, 20 * time.Millisecond},
		KeepAwake: func(on bool) {
			n.mu.Lock()
			n.awake = append(n.awake, on)
			n.mu.Unlock()
		},
	}, st, n.dir, (*fakeOffers)(n), slog.New(slog.DiscardHandler))
	n.svc.Register(srv)
	n.svc.Start()
	go srv.Serve()
	go func() { // los eventos deben leerse
		for range n.svc.Events() {
		}
	}()
	t.Cleanup(func() {
		n.svc.Stop()
		srv.Close()
		n.svc.Close()
		st.Close()
	})
	return n
}

func (n *tnode) addr() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(n.srv.Port()))
}

// asPeer es lo que el descubrimiento sabría de n.
func (n *tnode) asPeer(online bool, port int) discovery.Peer {
	return discovery.Peer{
		ID: n.id, IP: netip.MustParseAddr("127.0.0.1"), HTTPPort: port,
		Protocol: protocol.Version, Online: online, LastSeen: time.Now(),
	}
}

func (n *tnode) awakeCalls() []bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.awake)
}

// pairT conecta dos equipos: cada uno fija la identidad del otro.
func pairT(t *testing.T) (sender, receiver *tnode) {
	t.Helper()
	sender, receiver = newTNode(t, "emisor"), newTNode(t, "receptor")
	sender.other, receiver.other = receiver, sender
	ctx := context.Background()
	for _, p := range [][2]*tnode{{sender, receiver}, {receiver, sender}} {
		if err := p[0].st.UpsertPeer(ctx, store.Peer{
			ID: p[1].id, Hostname: p[1].id, IP: "127.0.0.1", LastSeen: time.Now().Add(-time.Hour),
			Fingerprint: p[1].idn.Fingerprint,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return sender, receiver
}

// fakeOffers entrega la oferta directamente a la base del otro equipo.
type fakeOffers tnode

func (f *fakeOffers) SendOffer(ctx context.Context, peerID, body string, t store.Transfer, _ bool) (store.Message, error) {
	n := (*tnode)(f)
	var b [16]byte
	rand.Read(b[:])
	t.ID = hex.EncodeToString(b[:])
	t.PeerID, t.Outgoing = peerID, true
	m := store.Message{ID: t.ID, PeerID: peerID, Body: body, Kind: store.KindFiles, Outgoing: true, At: time.Now(), SentAt: time.Now()}
	if _, err := n.st.InsertMessageWithTransfer(ctx, m, &t); err != nil {
		return store.Message{}, err
	}
	in := t
	in.PeerID, in.Outgoing = n.id, false
	in.Files = slices.Clone(t.Files)
	for i := range in.Files {
		in.Files[i].Path, in.Files[i].ModTime = "", time.Time{}
	}
	rm := m
	rm.PeerID, rm.Outgoing = n.id, false
	if _, err := n.other.st.InsertMessageWithTransfer(ctx, rm, &in); err != nil {
		return store.Message{}, err
	}
	return m, nil
}

func offerFile(t *testing.T, sender *tnode, size int) (store.Message, []byte) {
	t.Helper()
	data := make([]byte, size)
	rand.Read(data)
	p := filepath.Join(testutil.TempDir(t), "foto.jpg")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := sender.svc.Offer(context.Background(), sender.other.id, []Item{{Path: p}})
	if err != nil {
		t.Fatal(err)
	}
	return m, data
}

func waitTransfer(t *testing.T, n *tnode, id string, want store.TransferState) store.Transfer {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		tr, ok, err := n.st.Transfer(context.Background(), id)
		if err == nil && ok && tr.State == want {
			return tr
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: estado %v (error %q), se esperaba %v", n.id, tr.State, tr.Error, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func shortWake(t *testing.T) {
	old := wakeWait
	wakeWait = 300 * time.Millisecond
	t.Cleanup(func() { wakeWait = old })
}

// Un teléfono con la pantalla apagada deja de anunciarse, pero responde: la
// descarga no debe fallar con "el remitente no está conectado".
func TestDownloadFromSenderThatStoppedAnnouncing(t *testing.T) {
	shortWake(t)
	sender, receiver := pairT(t)
	receiver.dir.next = func(int) (discovery.Peer, bool) { return sender.asPeer(false, sender.srv.Port()), true }
	sender.dir.next = func(int) (discovery.Peer, bool) { return receiver.asPeer(false, receiver.srv.Port()), true }

	m, data := offerFile(t, sender, 300_000)
	if got := sender.awakeCalls(); !slices.Equal(got, []bool{true}) {
		t.Errorf("KeepAwake al ofrecer: %v", got)
	}
	if err := receiver.svc.Accept(context.Background(), m.ID); err != nil {
		t.Fatal(err)
	}
	tr := waitTransfer(t, receiver, m.ID, store.TransferCompleted)
	if got, _ := os.ReadFile(tr.Files[0].Path); !bytes.Equal(got, data) {
		t.Fatal("el archivo recibido no es igual al original")
	}
	if receiver.dir.refreshed == 0 {
		t.Error("no saludó al remitente que no se anunciaba")
	}
	// El aviso de "recibido" también llega aunque el destinatario no se anuncie.
	waitTransfer(t, sender, m.ID, store.TransferCompleted)
	if got := sender.awakeCalls(); !slices.Equal(got, []bool{true, false}) {
		t.Errorf("KeepAwake al terminar: %v", got)
	}
}

// Si el remitente cambió de IP y aún no se anunció, sirve la última IP desde
// la que habló (la de su oferta).
func TestDownloadUsesLastContactAddress(t *testing.T) {
	shortWake(t)
	sender, receiver := pairT(t)
	// Su IP de contacto (127.0.0.1, hace una hora) es la buena; el anuncio,
	// más viejo, dice otra que ya no responde.
	stale := sender.asPeer(false, sender.srv.Port())
	stale.IP = netip.MustParseAddr("192.0.2.1") // TEST-NET: no responde
	stale.LastSeen = time.Now().Add(-2 * time.Hour)
	receiver.dir.next = func(int) (discovery.Peer, bool) { return stale, true }
	m, _ := offerFile(t, sender, 1000)
	if err := receiver.svc.Accept(context.Background(), m.ID); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, receiver, m.ID, store.TransferCompleted)
}

// Mientras el remitente no responde se reintenta; cuando vuelve, se completa.
func TestDownloadRetriesUntilSenderAnswers(t *testing.T) {
	sender, receiver := pairT(t)
	dead := closedPort(t)
	receiver.dir.next = func(call int) (discovery.Peer, bool) {
		if call <= 2 {
			return sender.asPeer(true, dead), true
		}
		return sender.asPeer(true, sender.srv.Port()), true
	}
	m, _ := offerFile(t, sender, 1000)
	if err := receiver.svc.Accept(context.Background(), m.ID); err != nil {
		t.Fatal(err)
	}
	waitTransfer(t, receiver, m.ID, store.TransferCompleted)
}

// Si nunca responde, se rinde tras los reintentos y el error queda guardado
// aunque después se cancele.
func TestDownloadGivesUpAndKeepsLastError(t *testing.T) {
	sender, receiver := pairT(t)
	dead := closedPort(t)
	receiver.dir.next = func(int) (discovery.Peer, bool) { return sender.asPeer(true, dead), true }
	m, _ := offerFile(t, sender, 1000)
	if err := receiver.svc.Accept(context.Background(), m.ID); err != nil {
		t.Fatal(err)
	}
	tr := waitTransfer(t, receiver, m.ID, store.TransferFailed)
	if receiver.dir.calls < 4 {
		t.Errorf("intentos: %d", receiver.dir.calls)
	}
	if err := receiver.svc.Cancel(context.Background(), m.ID); err != nil {
		t.Fatal(err)
	}
	got := waitTransfer(t, receiver, m.ID, store.TransferCanceled)
	if got.Error != "" || got.LastError != tr.Error || tr.Error == "" {
		t.Errorf("Error = %q, LastError = %q (al fallar: %q)", got.Error, got.LastError, tr.Error)
	}
}

// Un envío anterior colgado (el destinatario dejó de leer) no debe impedir
// el reintento: la petición nueva lo reemplaza.
func TestStuckSendIsReplaced(t *testing.T) {
	sender, receiver := pairT(t)
	receiver.dir.next = func(int) (discovery.Peer, bool) { return sender.asPeer(true, sender.srv.Port()), true }
	m, data := offerFile(t, sender, 64<<20) // más que los búferes de TCP
	tr, _, err := receiver.st.Transfer(context.Background(), m.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Una descarga que lee un poco y se queda quieta, sin cerrar la conexión.
	ctx := context.Background()
	pctx, err := peer.ContextFor(ctx, receiver.st, sender.id)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := newFileRequest(pctx, sender.addr(), tr)
	resp, err := receiver.svc.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.CopyN(io.Discard, resp.Body, 1<<20); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "el envío colgado está activo", func() bool { return sender.svc.isActive(m.ID) })

	start := time.Now()
	if err := receiver.svc.Accept(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	got := waitTransfer(t, receiver, m.ID, store.TransferCompleted)
	if b, _ := os.ReadFile(got.Files[0].Path); !bytes.Equal(b, data) {
		t.Fatal("el archivo recibido no es igual al original")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("tardó %v: esperó al envío colgado", took)
	}
}

func newFileRequest(ctx context.Context, addr netip.AddrPort, tr store.Transfer) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr.String()+protocol.PathFile(tr.ID, 0), nil)
	if err == nil {
		req.Header.Set(protocol.TokenHeader, tr.Token)
	}
	return req, err
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("no pasó: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCandidateAddrs(t *testing.T) {
	now := time.Now()
	a := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	announced := discovery.Peer{IP: netip.MustParseAddr("192.168.1.10"), HTTPPort: 50101, LastSeen: now}
	tests := []struct {
		name    string
		p       discovery.Peer
		known   bool
		sp      store.Peer
		inStore bool
		want    []netip.AddrPort
	}{
		{"nada", discovery.Peer{}, false, store.Peer{}, false, nil},
		{"solo anuncio", announced, true, store.Peer{}, false, []netip.AddrPort{a("192.168.1.10:50101")}},
		{"misma IP", announced, true, store.Peer{IP: "192.168.1.10", LastSeen: now}, true, []netip.AddrPort{a("192.168.1.10:50101")}},
		{"solo contacto: puerto predeterminado", discovery.Peer{}, false, store.Peer{IP: "192.168.1.20"}, true,
			[]netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("192.168.1.20"), protocol.DefaultHTTPPort)}},
		{"contacto más reciente primero", announced, true, store.Peer{IP: "192.168.1.20", LastSeen: now.Add(time.Second)}, true,
			[]netip.AddrPort{a("192.168.1.20:50101"), a("192.168.1.10:50101")}},
		{"anuncio más reciente primero", announced, true, store.Peer{IP: "192.168.1.20", LastSeen: now.Add(-time.Second)}, true,
			[]netip.AddrPort{a("192.168.1.10:50101"), a("192.168.1.20:50101")}},
		{"IP de contacto inválida", announced, true, store.Peer{IP: "?"}, true, []netip.AddrPort{a("192.168.1.10:50101")}},
	}
	for _, tt := range tests {
		if got := candidateAddrs(tt.p, tt.known, tt.sp, tt.inStore); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, se esperaba %v", tt.name, got, tt.want)
		}
	}
}

func TestTransientErrors(t *testing.T) {
	plain := io.ErrUnexpectedEOF
	if isTransient(plain) || isConnectError(plain) {
		t.Error("un error común no es pasajero")
	}
	if !isTransient(transient(plain)) || isConnectError(transient(plain)) {
		t.Error("transient")
	}
	ce := transientError{err: plain, connect: true}
	if !isTransient(ce) || !isConnectError(ce) {
		t.Error("de conexión")
	}
	if !strings.Contains(transient(plain).Error(), plain.Error()) {
		t.Error("el mensaje debe conservarse")
	}
}
