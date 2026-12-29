BIN_NAME ?= zerven
INSTALL_DIR ?= $(HOME)/.local/bin

.PHONY: test vet build install clean docker

vet:
	go vet ./...

test: vet
	go test -v -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ./bin/$(BIN_NAME) .

install: test
	@mkdir -p "$(INSTALL_DIR)"
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$(INSTALL_DIR)/$(BIN_NAME)" .
	@chmod +x "$(INSTALL_DIR)/$(BIN_NAME)"
	@echo "Installed: $$($(INSTALL_DIR)/$(BIN_NAME) -version)"

docker:
	docker build -t $(BIN_NAME):latest .

clean:
	rm -rf ./bin ./dist
