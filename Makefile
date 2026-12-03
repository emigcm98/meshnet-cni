DOCKER_IMAGE := ghcr.io/emigcm98/meshnet
GOPATH ?= ${HOME}/go

COMMIT := $(shell git describe --dirty --always)

include .mk/kind.mk
include .mk/kustomize.mk
include .mk/buf.mk

.PHONY: all
all: docker

## Check formatting and vet
lint:
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...

## Run unit tests
test:
	go test ./...

## Run the tests that need network namespaces of their own, as root, with the user's module cache;
## one package at a time, since they all wire in the host's netns and one's clean-up can take another's links
test-root:
	sudo env "PATH=$$PATH" "GOMODCACHE=$$(go env GOMODCACHE)" go test -p 1 -count=1 ./utils/wireutil/... ./daemon/...

# Build local binaries
local-build:
	CGO_ENABLED=0 GOOS=linux go build -o meshnet github.com/emigcm98/meshnet-cni/plugin 
	CGO_ENABLED=1 GOOS=linux go build -o meshnetd github.com/emigcm98/meshnet-cni/daemon

# Remove local binaries
local-clean:
	@[ -f ./meshnet ] && rm meshnet || true
	@[ -f ./meshnetd ] && rm meshnetd || true


.PHONY: docker
## Build the docker image; the published images come from the Image workflow
docker:
	docker build --tag ${DOCKER_IMAGE}:${COMMIT} -f docker/Dockerfile .

## Generate GRPC code
proto: buf-generate

## Targets below are for integration testing only

.PHONY: up
## Build test environment
up: kind-start

.PHONY: down
## Destroy test environment
down: kind-stop

.PHONY: e2e
## Run the end-to-end test
e2e: wait-for-meshnet
	kubectl apply -f tests/3node.yml
	kubectl wait --timeout=120s --for condition=Ready pod -l test=3node 
	kubectl exec r1 -- ping -c 1 12.12.12.2
	kubectl exec r1 -- ping -c 1 13.13.13.3
	kubectl exec r2 -- ping -c 1 23.23.23.3

.PHONY: e2e-mlink
## Run the end-to-end test with multi-links between a pair of nodes
e2e-mlink: wait-for-meshnet
	kubectl apply -f tests/3node-mlink.yml
	kubectl wait --timeout=120s --for condition=Ready pod -l test=3node-mlink --namespace=mlink
	kubectl exec r1 -n mlink -- ping -c 1 10.10.10.2
	kubectl exec r1 -n mlink -- ping -c 1 11.11.11.2
	kubectl exec r1 -n mlink -- ping -c 1 12.12.12.2
	kubectl exec r1 -n mlink -- ping -c 1 13.13.13.2
	kubectl exec r1 -n mlink -- ping -c 1 20.20.20.2
	kubectl exec r1 -n mlink -- ping -c 1 21.21.21.2
	kubectl exec r1 -n mlink -- ping -c 1 22.22.22.2
	kubectl exec r1 -n mlink -- ping -c 1 23.23.23.2
	kubectl exec r2 -n mlink -- ping -c 1 30.30.30.2
	kubectl exec r2 -n mlink -- ping -c 1 31.31.31.2
	kubectl exec r2 -n mlink -- ping -c 1 32.32.32.2
	kubectl exec r2 -n mlink -- ping -c 1 33.33.33.2

.PHONY: eviction
## Recreate a pod on its peer's worker and back, six steps with a ping each (fails until the daemon reconciles links)
eviction: wait-for-meshnet
	tests/eviction.sh

.PHONY: live-links
## Add and remove a veth and a vxlan on running pods, checking that no pod restarts
live-links: wait-for-meshnet
	tests/live-links.sh

.PHONY: off-links
## Switch pods off and on and shut a port, checking that the neighbour keeps its interfaces and follows the carrier
off-links: wait-for-meshnet
	tests/off-links.sh

.PHONY: declared
## Check the interface as declared: born so, unplugged and plugged back, changed live, the workload's changes kept
declared: wait-for-meshnet
	tests/declared.sh

.PHONY: shaping
## Check the shaping of links: per direction, on one node and across nodes, changed live, kept across a recreation
shaping: wait-for-meshnet
	tests/shaping.sh

.PHONY: status
## Check each link's status, its events and the daemon's metrics
status: wait-for-meshnet
	tests/status.sh

.PHONY: offloads
## Check the tx offloads of the pod ends: the kernel's by default, off and back live, what they buy a TCP stream, and loss per packet with them on
offloads: wait-for-meshnet
	tests/offloads.sh

.PHONY: mac
## Check that a pod made again, on its node and on the other, keeps its MACs, and that a neighbour behind a bridge reaches it at once
mac: wait-for-meshnet
	tests/mac.sh

## Check that an interface deleted in a running pod is back at once, within a node and across nodes, with its row
remade: wait-for-meshnet
	tests/remade.sh

.PHONY: linerate
## Check the line rate of links: on one node and across nodes, under the shaping, each changed live without the other, kept across a recreation
linerate: wait-for-meshnet
	tests/linerate.sh

.PHONY: netem
## Check netem's distribution, gemodel and slot: changed live, under a line rate, across nodes, on an uplink, through restarts
netem: wait-for-meshnet
	tests/netem.sh

wait-for-meshnet:
	kubectl wait --for condition=Ready pod -l name=meshnet -n meshnet   
	sleep 5

.PHONY: install
## Install meshnet into a test cluster
install: kind-load kind-wait-for-cni kustomize kind-connect
	$(GOPATH)/bin/kustomize build manifests/overlays/e2e | kubectl apply -f -

.PHONY: uninstall
## Uninstall meshnet from a test cluster
uninstall: kind-connect
	-$(GOPATH)/bin/kustomize build manifests/overlays/e2e | kubectl delete -f -

# From: https://gist.github.com/klmr/575726c7e05d8780505a
help:
	@echo "$$(tput sgr0)";sed -ne"/^## /{h;s/.*//;:d" -e"H;n;s/^## //;td" -e"s/:.*//;G;s/\\n## /---/;s/\\n/ /g;p;}" ${MAKEFILE_LIST}|awk -F --- -v n=$$(tput cols) -v i=15 -v a="$$(tput setaf 6)" -v z="$$(tput sgr0)" '{printf"%s%*s%s ",a,-i,$$1,z;m=split($$2,w," ");l=n-i;for(j=1;j<=m;j++){l-=length(w[j])+1;if(l<= 0){l=n-i-length(w[j])-1;printf"\n%*s ",-i," ";}printf"%s ",w[j];}printf"\n";}'
