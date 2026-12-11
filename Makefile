# Shokai - build & run helpers
#
# The build is CGO-free (pure-Go SQLite driver), so the result is a
# single static binary that can be copied to any machine on the LAN.

BINARY := shokai
DB     := shokai.db
ADDR   := :8080
# Release builds may set VERSION=v0.2.0; unstamped builds report dev/VCS.
VERSION ?=
LDFLAGS := $(if $(VERSION),-X shokai/internal/version.Version=$(VERSION),)

.PHONY: build run seed demo clean fmt vet

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/shokai

run: build
	./$(BINARY) serve -addr $(ADDR) -db $(DB)

seed: build
	./$(BINARY) seed -db $(DB)

# Build, seed demo data if the DB is empty, and serve.
demo: build
	./$(BINARY) serve -addr 127.0.0.1:8080 -db $(DB) -seed

fmt:
	gofmt -w .

vet:
	go vet ./...

clean:
	rm -f $(BINARY) $(DB) $(DB)-wal $(DB)-shm
