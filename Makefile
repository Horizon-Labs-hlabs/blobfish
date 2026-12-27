VERSION ?= dev
.PHONY: test integration gui dr image vuln lint
test:        ; scripts/go.sh vet ./... && scripts/go.sh test ./...
lint:        ; docker run --rm -v "$(CURDIR)":/src:ro -w /src -v blobfish-gomod:/go/pkg/mod -v blobfish-lintcache:/root/.cache golangci/golangci-lint:v2.16.0@sha256:8e228091f8898f4c47250baee41ec2a45efe3a4e8d34872a3d041b05ce86ff93 golangci-lint run --timeout 9m
integration: ; test/e2e/run.sh && COMPAT=1 test/e2e/run.sh
image:       ; docker build -t blobfish:dev --build-arg VERSION=$(VERSION) .
gui: image   ; test/e2e/gui.sh
dr:          ; test/e2e/dr.sh
vuln:        ; scripts/go.sh run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
