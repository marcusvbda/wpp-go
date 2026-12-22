package whatsapp

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/types"
)

func TestSessionDatabaseSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	// Caminho com os caracteres que uma URI precisa escapar.
	dir := filepath.Join(t.TempDir(), "dados ?#%")
	log := newLibraryLogger(slog.New(slog.DiscardHandler))

	container, err := openSession(ctx, dir, log)
	if err != nil {
		t.Fatal(err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if device.ID != nil {
		t.Fatal("banco novo já veio pareado")
	}
	// Grava um aparelho inventado, como o pareamento faria.
	id := types.NewADJID("5511999990000", 0, 1)
	device.ID = &id
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, sessionFile)
	for _, name := range []string{path, path + "-wal", dir} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s: permissão %o aberta a outros usuários", name, perm)
		}
	}
	if err := container.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	transport := New(Options{DataDir: dir, Logger: slog.New(slog.DiscardHandler)}, nil, nil)
	client, db, err := transport.openClient(ctx) // não conecta
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := client.OwnID(); got == nil || *got != id {
		t.Fatalf("aparelho reaberto = %v, quero %v", got, id)
	}
	meow := client.(meowClient)
	if !meow.EnableAutoReconnect || !meow.InitialAutoReconnect {
		t.Fatal("reconexão automática desligada")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("permissão não foi restringida: %v %v", info, err)
	}
}

func TestStartReportsSessionError(t *testing.T) {
	// A pasta de dados é um arquivo.
	file := filepath.Join(t.TempDir(), "arquivo")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	transport := New(Options{DataDir: file, Logger: slog.New(slog.DiscardHandler)}, nil, nil)
	defer transport.Stop()
	if err := transport.Start(context.Background()); err == nil {
		t.Fatal("quero erro ao abrir a sessão")
	}
}

func TestLibraryLoggerDropsDebug(t *testing.T) {
	var out bytes.Buffer
	handler := slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})
	log := newLibraryLogger(slog.New(handler)).Sub("Recv")

	log.Debugf("conteúdo %s", "secreto")
	if out.Len() != 0 {
		t.Fatalf("debug da biblioteca vazou: %s", out.String())
	}
	log.Infof("linha %d", 1)
	log.Warnf("linha %d", 2)
	log.Errorf("linha %d", 3)
	for _, want := range []string{"level=INFO", "level=WARN", "level=ERROR", "linha 3", "componente=whatsmeow/Recv"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("falta %q em %s", want, out.String())
		}
	}
}

func TestLibraryLoggerMasksPhones(t *testing.T) {
	var out bytes.Buffer
	log := newLibraryLogger(slog.New(slog.NewTextHandler(&out, nil)))

	const phone = "5500911112222"
	for _, jid := range []string{
		phone + "@s.whatsapp.net",
		phone + "@lid",
		phone + "@c.us",
		phone + ":12@s.whatsapp.net",
		phone + ".0:12@s.whatsapp.net",
		phone + "_1:3@lid",
		phone + "-1600000000@g.us",
		// Endereço Signal, como a biblioteca o cita nos erros de sessão.
		phone + ":0",
		phone + "_1:12",
	} {
		out.Reset()
		log.Warnf("Error decrypting message %s from %s: %v", "3EB0ABC123456789", jid, "no session")
		got := out.String()
		if strings.Contains(got, phone) {
			t.Errorf("%s: número inteiro no log: %s", jid, got)
		}
		want := "Error decrypting message 3EB0ABC123456789 from " +
			strings.Replace(jid, phone, "****2222", 1) + ": no session"
		if !strings.Contains(got, want) {
			t.Errorf("%s: quero %q em %s", jid, want, got)
		}
	}

	// Vários na mesma linha, e o que não é telefone fica como está.
	out.Reset()
	log.Errorf("%s in %s at %s (id %s, took %d:%d)", types.NewJID(phone, types.DefaultUserServer),
		types.NewJID(phone, types.HiddenUserServer), "127.0.0.1:5222", "1600000000123", 10, 30)
	want := "****2222@s.whatsapp.net in ****2222@lid at 127.0.0.1:5222 (id 1600000000123, took 10:30)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("quero %q em %s", want, out.String())
	}
}
