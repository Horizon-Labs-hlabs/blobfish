VERSION ?= dev
.PHONY: test integration gui dr image vuln
test:        ; scripts/go.sh vet ./... && scripts/go.sh test ./...
integration: ; test/e2e/run.sh && COMPAT=1 test/e2e/run.sh
image:       ; docker build -t blobfish:dev --build-arg VERSION=$(VERSION) .
gui: image   ; test/e2e/gui.sh
dr:          ; test/e2e/dr.sh
vuln:        ; scripts/go.sh run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
