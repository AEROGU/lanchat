package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AEROGU/lanchat/internal/testutil"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	// Ruta con espacios y acentos, como suele pasar en %APPDATA%.
	dir := filepath.Join(testutil.TempDir(t), "carpeta con espacios ñ")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "lanchat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestPeersKeepAlias(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	p := Peer{ID: "a", Name: "Juan", Hostname: "PC-A", IP: "192.168.1.2", LastSeen: time.Now()}
	if err := s.UpsertPeer(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAlias(ctx, "a", "Contabilidad"); err != nil {
		t.Fatal(err)
	}
	p.IP = "192.168.1.3"
	if err := s.UpsertPeer(ctx, p); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Peer(ctx, "a")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got.Alias != "Contabilidad" || got.IP != "192.168.1.3" {
		t.Errorf("got %+v", got)
	}
	if err := s.SetAlias(ctx, "nadie", "x"); err == nil {
		t.Error("alias a contacto inexistente debía fallar")
	}
}

func TestMessagesPendingAndHistory(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	base := time.UnixMilli(1_700_000_000_000)

	for i, id := range []string{"m1", "m2", "m3"} {
		m := Message{ID: id, PeerID: "a", Outgoing: true, Body: id,
			At: base.Add(time.Duration(i) * time.Second), SentAt: base, Status: StatusPending}
		if ok, err := s.InsertMessage(ctx, m); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if ok, _ := s.InsertMessage(ctx, Message{ID: "m1", PeerID: "a"}); ok {
		t.Error("un ID repetido no debe insertarse")
	}
	if err := s.MarkDelivered(ctx, "m1"); err != nil {
		t.Fatal(err)
	}

	pend, err := s.Pending(ctx, "a")
	if err != nil || len(pend) != 2 || pend[0].ID != "m2" || pend[1].ID != "m3" {
		t.Fatalf("pending = %+v, %v", pend, err)
	}
	peers, _ := s.PeersWithPending(ctx)
	if len(peers) != 1 || peers[0] != "a" {
		t.Errorf("PeersWithPending = %v", peers)
	}

	h, err := s.History(ctx, "a", "", 2)
	if err != nil || len(h) != 2 || h[0].ID != "m2" || h[1].ID != "m3" {
		t.Fatalf("últimos 2 = %+v, %v", h, err)
	}
	h, _ = s.History(ctx, "a", h[0].ID, 10)
	if len(h) != 1 || h[0].ID != "m1" || h[0].Status != StatusDelivered {
		t.Fatalf("página anterior = %+v", h)
	}
}

func TestUnread(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Now()
	msgs := []Message{
		{ID: "1", PeerID: "a", Body: "x", At: now, SentAt: now, Status: StatusDelivered, Unread: true},
		{ID: "2", PeerID: "a", Body: "x", At: now, SentAt: now, Status: StatusDelivered, Unread: true},
		{ID: "3", PeerID: "b", Body: "x", At: now, SentAt: now, Status: StatusDelivered, Unread: true},
		{ID: "4", PeerID: "b", Body: "x", At: now, SentAt: now, Outgoing: true},
	}
	for _, m := range msgs {
		if _, err := s.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := s.UnreadCounts(ctx)
	if err != nil || counts["a"] != 2 || counts["b"] != 1 {
		t.Fatalf("counts = %v, %v", counts, err)
	}
	if changed, err := s.MarkRead(ctx, "a", true); err != nil || !changed {
		t.Fatalf("MarkRead = %v, %v", changed, err)
	}
	if changed, _ := s.MarkRead(ctx, "a", true); changed {
		t.Error("la segunda vez no debía cambiar nada")
	}
	counts, _ = s.UnreadCounts(ctx)
	if _, ok := counts["a"]; ok || counts["b"] != 1 {
		t.Errorf("counts tras leer = %v", counts)
	}
	h, _ := s.History(ctx, "b", "", 10)
	if len(h) != 2 || !h[0].Unread && !h[1].Unread {
		t.Errorf("historial debía conservar unread: %+v", h)
	}
}

func TestLastMessages(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	t0 := time.UnixMilli(1_700_000_000_000)
	msgs := []Message{
		{ID: "1", PeerID: "a", Body: "x", At: t0, SentAt: t0},
		{ID: "2", PeerID: "a", Body: "x", At: t0.Add(2 * time.Minute), SentAt: t0, Outgoing: true},
		{ID: "3", PeerID: "b", Body: "x", At: t0.Add(time.Minute), SentAt: t0},
		// De sala: cuenta para la sala, no para el contacto que lo escribió.
		{ID: "4", PeerID: "b", Body: "x", At: t0.Add(5 * time.Minute), SentAt: t0, RoomID: "r1"},
	}
	for _, m := range msgs {
		if _, err := s.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	last, err := s.LastMessages(ctx)
	if err != nil || len(last) != 2 || last["a"].ID != "2" || !last["a"].Outgoing || last["b"].ID != "3" {
		t.Fatalf("LastMessages = %+v, %v", last, err)
	}
	if m, ok, err := s.LastMessage(ctx, "a"); err != nil || !ok || m.ID != "2" || !m.At.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("LastMessage(a) = %+v %v %v", m, ok, err)
	}
	if _, ok, err := s.LastMessage(ctx, "nadie"); err != nil || ok {
		t.Errorf("LastMessage(nadie) = %v %v", ok, err)
	}
	rooms, err := s.RoomLastMessages(ctx)
	if err != nil || len(rooms) != 1 || rooms["r1"].ID != "4" {
		t.Fatalf("RoomLastMessages = %+v, %v", rooms, err)
	}
	if m, ok, err := s.RoomLastMessage(ctx, "r1"); err != nil || !ok || m.ID != "4" {
		t.Errorf("RoomLastMessage(r1) = %+v %v %v", m, ok, err)
	}
}

func TestTransfers(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Now()
	mod := time.Unix(1_700_000_000, 123456789)
	tr := Transfer{
		ID: "o1", PeerID: "a", Outgoing: true, State: TransferOffered, Token: "tok",
		ExpiresAt: now.Add(time.Hour),
		Files: []TransferFile{
			{Index: 0, Name: "informe.pdf", Size: 1000, ModTime: mod, Path: `C:\docs\informe.pdf`},
			{Index: 1, Name: "foto.jpg", Size: 2000, Path: `C:\docs\foto.jpg`, Thumb: []byte("jpeg")},
		},
	}
	m := Message{ID: "o1", PeerID: "a", Outgoing: true, Body: "2 archivos", At: now, SentAt: now, Kind: KindFiles}
	if ok, err := s.InsertMessageWithTransfer(ctx, m, &tr); err != nil || !ok {
		t.Fatal(ok, err)
	}
	// Repetir el mensaje no debe duplicar ni fallar por la transferencia.
	if ok, err := s.InsertMessageWithTransfer(ctx, m, &tr); err != nil || ok {
		t.Fatalf("repetido: %v %v", ok, err)
	}

	got, ok, err := s.Transfer(ctx, "o1")
	if err != nil || !ok || got.TotalSize() != 3000 || len(got.Files) != 2 || !got.Files[0].ModTime.Equal(mod) {
		t.Fatalf("Transfer = %+v %v %v", got, ok, err)
	}
	if h, _ := s.History(ctx, "a", "", 1); len(h) != 1 || h[0].Kind != KindFiles {
		t.Errorf("el mensaje debía ser KindFiles: %+v", h)
	}

	// Miniaturas: al listar solo se indica si hay; los bytes, con Thumbs.
	if got.Files[0].HasThumb || !got.Files[1].HasThumb || got.Files[1].Thumb != nil {
		t.Errorf("HasThumb/Thumb al leer: %+v", got.Files)
	}
	if err := s.SetThumb(ctx, "o1", 0, []byte("pdf?")); err != nil {
		t.Fatal(err)
	}
	if th, err := s.Thumbs(ctx, "o1"); err != nil || string(th[0]) != "pdf?" || string(th[1]) != "jpeg" {
		t.Errorf("Thumbs = %v, %v", th, err)
	}

	if err := s.SetTransferState(ctx, "o1", TransferDownloading, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFileDone(ctx, "o1", 1, ""); err != nil {
		t.Fatal(err)
	}
	active, err := s.TransfersInState(ctx, true, TransferOffered, TransferDownloading)
	if err != nil || len(active) != 1 || !active[0].Files[1].Done || active[0].Files[1].Path != `C:\docs\foto.jpg` {
		t.Fatalf("activas = %+v, %v", active, err)
	}
	byID, err := s.TransfersByID(ctx, []string{"o1", "nada"})
	if err != nil || len(byID) != 1 || byID["o1"].State != TransferDownloading {
		t.Errorf("TransfersByID = %+v, %v", byID, err)
	}
	// El último error queda aunque después se cancele (Error se borra).
	if err := s.SetTransferState(ctx, "o1", TransferFailed, "sin conexión"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTransferState(ctx, "o1", TransferCanceled, ""); err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.Transfer(ctx, "o1"); err != nil || got.Error != "" || got.LastError != "sin conexión" {
		t.Errorf("Error = %q, LastError = %q, %v", got.Error, got.LastError, err)
	}
	if err := s.SetTransferState(ctx, "nada", TransferCanceled, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("estado de una transferencia inexistente: %v", err)
	}
}

// Mensajes en el mismo milisegundo no deben perderse al paginar.
func TestHistorySameMillisecond(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	at := time.UnixMilli(1_700_000_000_000)
	for _, id := range []string{"a1", "a2", "a3", "a4"} {
		if _, err := s.InsertMessage(ctx, Message{ID: id, PeerID: "p", Body: id, At: at, SentAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	before := ""
	for {
		page, err := s.History(ctx, "p", before, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for i := len(page) - 1; i >= 0; i-- {
			got = append(got, page[i].ID)
		}
		before = page[0].ID
	}
	if strings.Join(got, ",") != "a4,a3,a2,a1" {
		t.Errorf("paginado = %v", got)
	}
}

func TestReadReceipts(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	now := time.Now()
	for _, m := range []Message{
		{ID: "in1", PeerID: "a", Body: "x", At: now, SentAt: now, Unread: true},
		{ID: "in2", PeerID: "a", Body: "x", At: now, SentAt: now, Unread: true},
		{ID: "out1", PeerID: "a", Outgoing: true, Body: "x", At: now, SentAt: now},
		{ID: "out2", PeerID: "b", Outgoing: true, Body: "x", At: now, SentAt: now},
	} {
		if _, err := s.InsertMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	// Leer con avisos activados deja los avisos pendientes.
	s.MarkRead(ctx, "a", true)
	ids, _ := s.PendingReceipts(ctx, "a", 10)
	peers, _ := s.PeersWithPendingReceipts(ctx)
	if strings.Join(ids, ",") != "in1,in2" || len(peers) != 1 {
		t.Fatalf("pendientes = %v, %v", ids, peers)
	}
	s.ClearReceipts(ctx, ids)
	if ids, _ := s.PendingReceipts(ctx, "a", 10); len(ids) != 0 {
		t.Errorf("tras limpiar quedan %v", ids)
	}

	// "a" avisa que leyó: solo cambia lo que le enviamos a "a".
	at := time.UnixMilli(1_700_000_000_000)
	got, err := s.MarkReadByPeer(ctx, "a", []string{"out1", "out2", "in1"}, at)
	if err != nil || len(got) != 1 || got[0].ID != "out1" || !got[0].ReadAt.Equal(at) {
		t.Fatalf("MarkReadByPeer = %+v, %v", got, err)
	}
	if h, _ := s.History(ctx, "b", "", 1); !h[0].ReadAt.IsZero() {
		t.Error("no debía marcar mensajes de otro contacto")
	}
}

func TestGroups(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.UpsertPeer(ctx, Peer{ID: "a", Hostname: "PC-A"})
	if err := s.SetGroup(ctx, "a", "Ventas"); err != nil {
		t.Fatal(err)
	}
	s.UpsertPeer(ctx, Peer{ID: "a", Hostname: "PC-A2"}) // un anuncio no borra el grupo
	if p, _, _ := s.Peer(ctx, "a"); p.Group != "Ventas" || p.Hostname != "PC-A2" {
		t.Errorf("peer = %+v", p)
	}
	if err := s.SetGroup(ctx, "nadie", "x"); err == nil {
		t.Error("grupo a un contacto inexistente debía fallar")
	}
}

func TestFingerprintPinning(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	s.UpsertPeer(ctx, Peer{ID: "a", Fingerprint: "huella-1"})
	s.UpsertPeer(ctx, Peer{ID: "a", Fingerprint: "huella-2"}) // un anuncio no la cambia
	if p, _, _ := s.Peer(ctx, "a"); p.Fingerprint != "huella-1" {
		t.Fatalf("huella fijada = %q", p.Fingerprint)
	}
	if err := s.SetFingerprint(ctx, "a", "huella-2"); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := s.Peer(ctx, "a"); p.Fingerprint != "huella-2" {
		t.Errorf("tras confiar = %q", p.Fingerprint)
	}
}

func TestRooms(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	r := Room{ID: "r1", Name: "Ventas", Members: []string{"yo", "a", "b"}, Version: 2}
	if err := s.SaveRoom(ctx, r); err != nil {
		t.Fatal(err)
	}
	// Una versión vieja no reemplaza a la local; una nueva sí.
	if ok, _ := s.ApplyRoom(ctx, Room{ID: "r1", Name: "Vieja", Members: []string{"yo"}, Version: 1}); ok {
		t.Error("no debía aplicar una versión vieja")
	}
	if ok, _ := s.ApplyRoom(ctx, Room{ID: "r1", Name: "Ventas 2026", Members: []string{"yo", "a", "b", "c"}, Version: 3}); !ok {
		t.Error("debía aplicar la versión nueva")
	}
	got, ok, err := s.Room(ctx, "r1")
	if err != nil || !ok || got.Name != "Ventas 2026" || len(got.Members) != 4 {
		t.Fatalf("Room = %+v %v %v", got, ok, err)
	}

	now := time.Now()
	m := Message{ID: "m1", Outgoing: true, Body: "hola sala", At: now, SentAt: now, RoomID: "r1"}
	if err := s.InsertRoomMessage(ctx, m, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.PeersWithPending(ctx); strings.Join(p, ",") != "a,b" {
		t.Errorf("PeersWithPending = %v", p)
	}
	if done, _ := s.MarkRoomDelivered(ctx, "m1", "a"); done {
		t.Error("faltaba b")
	}
	if pend, _ := s.PendingRoomDeliveries(ctx, "b"); len(pend) != 1 || pend[0].RoomID != "r1" {
		t.Errorf("pendientes de b = %+v", pend)
	}
	if done, _ := s.MarkRoomDelivered(ctx, "m1", "b"); !done {
		t.Error("ya lo tenían todos")
	}

	// Entrante de la sala: cuenta como no leído de la sala, no del contacto.
	s.InsertMessage(ctx, Message{ID: "m2", PeerID: "a", Body: "hola", At: now, SentAt: now, RoomID: "r1", Unread: true})
	if c, _ := s.UnreadCounts(ctx); c["a"] != 0 {
		t.Errorf("el mensaje de sala no debía contar en el contacto: %v", c)
	}
	if c, _ := s.RoomUnreadCounts(ctx); c["r1"] != 1 {
		t.Errorf("RoomUnreadCounts = %v", c)
	}
	if h, _ := s.History(ctx, "a", "", 10); len(h) != 0 {
		t.Errorf("el historial 1 a 1 no debía incluir la sala: %+v", h)
	}
	if h, _ := s.RoomHistory(ctx, "r1", "", 10); len(h) != 2 || h[1].ID != "m2" {
		t.Errorf("RoomHistory = %+v", h)
	}
	if changed, _ := s.MarkRoomRead(ctx, "r1"); !changed {
		t.Error("MarkRoomRead")
	}
}

func TestPhotos(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	if _, _, ok, err := s.Photo(ctx, "a"); ok || err != nil {
		t.Fatalf("sin foto: ok=%v err=%v", ok, err)
	}
	if err := s.SetPhoto(ctx, "a", "id1", []byte("jpg1")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPhoto(ctx, "a", "id2", []byte("jpg2")); err != nil {
		t.Fatal(err)
	}
	s.SetPhoto(ctx, "b", "idb", []byte("jpgb"))
	if id, data, ok, err := s.Photo(ctx, "a"); !ok || err != nil || id != "id2" || string(data) != "jpg2" {
		t.Fatalf("Photo(a) = %q %q %v %v", id, data, ok, err)
	}
	if ids, err := s.PhotoIDs(ctx); err != nil || len(ids) != 2 || ids["a"] != "id2" || ids["b"] != "idb" {
		t.Fatalf("PhotoIDs = %v %v", ids, err)
	}
	if err := s.DeletePhoto(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := s.Photo(ctx, "a"); ok {
		t.Error("la foto de a debía borrarse")
	}
	if err := s.Wipe(ctx); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.PhotoIDs(ctx); len(ids) != 0 {
		t.Errorf("Wipe debía borrar las fotos: %v", ids)
	}
}
