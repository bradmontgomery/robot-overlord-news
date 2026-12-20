BINARY      := news_site
DEPLOY_USER ?= ec2-user
DEPLOY_HOST ?= $(error Set DEPLOY_HOST=<host-or-ip>)
SSH_KEY     ?= $(error Set SSH_KEY=<path-to-pem> in .envrc)

# Optional build-time override for the canonical origin baked into the binary
# (used for absolute links in /rss). Defaults to the in-code production value.
# For local dev RSS links you can run: make run SITE_BASE_URL=http://localhost:8080
SITE_BASE_URL ?=

.PHONY: all build run clean test fmt vet tidy deploy

all: build

build:
	go build $(if $(SITE_BASE_URL),-ldflags "-X main.siteBaseURL=$(SITE_BASE_URL)") -o $(BINARY) .

run: build
	./$(BINARY)

test:
	go test ./...

fmt:
	gofmt -w .

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -f $(BINARY)

# Deploy app to EC2: build binary, sync files, restart service
# Usage: make deploy DEPLOY_HOST=news.yourdomain.com
deploy: build
	rsync -avz --progress -e "ssh -i $(SSH_KEY)" \
	  $(BINARY) \
	  $(DEPLOY_USER)@$(DEPLOY_HOST):/opt/news/
	ssh -i $(SSH_KEY) $(DEPLOY_USER)@$(DEPLOY_HOST) 'sudo systemctl restart news && sudo systemctl status news --no-pager'
