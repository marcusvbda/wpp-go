package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const root = "../.."

// Só o transporte (e quem o monta) depende da biblioteca do WhatsApp, e o
// transporte não depende de nada que carregue regra de cliente.
func TestLayers(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Deps " "}}`, "./...")
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}

	const (
		library   = "go.mau.fi/whatsmeow"
		transport = "wpp-go/internal/transport/whatsapp"
		server    = "wpp-go/cmd/server"
	)
	within := func(pkg, base string) bool { return pkg == base || strings.HasPrefix(pkg, base+"/") }
	forbidden := []string{"brain", "tools", "llm", "config", "store"}

	usesLibrary := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		pkg, deps := fields[0], fields[1:]
		for _, dep := range deps {
			if within(dep, library) {
				usesLibrary[pkg] = true
			}
			if pkg != transport {
				continue
			}
			for _, name := range forbidden {
				if within(dep, "wpp-go/internal/"+name) {
					t.Errorf("o transporte depende de %s", dep)
				}
			}
		}
	}
	for pkg := range usesLibrary {
		if pkg != transport && pkg != server {
			t.Errorf("%s depende de %s", pkg, library)
		}
	}
	// Sem isto, uma lista vazia passaria em tudo.
	if !usesLibrary[transport] || !usesLibrary[server] {
		t.Errorf("dependências não encontradas: %v", usesLibrary)
	}
}

// O código não sabe do que trata cliente nenhum: os assuntos ficam em configs/.
func TestAgnosticCode(t *testing.T) {
	words := []string{"ingresso", "festa", "machucou", "procon", "consultar_precos", "consultar_horarios", "divercity"}
	// O único lugar em que um cliente é citado: o tenant usado sem TENANT_CONFIG.
	const defaultTenant = `get("tenant_config", "configs/divercity.yaml")`

	files, defaults := 0, 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		text := strings.ToLower(string(data))
		if strings.HasSuffix(filepath.ToSlash(path), "internal/config/env.go") {
			defaults += strings.Count(text, defaultTenant)
			text = strings.ReplaceAll(text, defaultTenant, "")
		}
		for _, word := range words {
			if strings.Contains(text, word) {
				t.Errorf("%s contém %q", path, word)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files == 0 || defaults != 1 {
		t.Errorf("arquivos = %d, tenant padrão = %d", files, defaults)
	}
}
