# Precisa funcionar no make 3.81, o do macOS.

BINARY := bin/wpp-go
IMAGE := wpp-go:latest
# Arquitetura da imagem, como linux/amd64. Vazia = a desta máquina.
PLATFORM ?=

.PHONY: run test build docker

# O "exec" entrega o Ctrl+C e o SIGTERM direto ao serviço.
run: .env build
	set -a; . ./.env; set +a; exec ./$(BINARY)

# Sem dependências: o make só executa a regra quando o .env não existe. O "if"
# protege o arquivo também de um "make -B".
.env:
	@if [ ! -e .env ]; then \
		umask 077; \
		token=$$(openssl rand -hex 32) || exit 1; \
		sed "s/^API_TOKEN=.*/API_TOKEN=$$token/" .env.example > .env.tmp || exit 1; \
		chmod 600 .env.tmp && mv .env.tmp .env || exit 1; \
		echo "Criado $(CURDIR)/.env (permissão 0600) com um API_TOKEN novo. Revise antes de usar."; \
	fi

test:
	go vet ./...
	go test ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BINARY) ./cmd/server

docker:
	docker build $(if $(PLATFORM),--platform $(PLATFORM)) -t $(IMAGE) .
