GO_TOOL := go tool -modfile=../../internal/tools/mixin/go.mod
JSONNET_FMT := $(GO_TOOL) jsonnetfmt -n 2 --max-blank-lines 1 --string-style s --comment-style s
ALERTMANAGER_ALERTS := alertmanager_alerts.yaml

default: vendor build dashboards_out

all: fmt build

vendor: 
	$(GO_TOOL) jb install

fmt:
	find . -name 'vendor' -prune -o -name '*.libsonnet' -print -o -name '*.jsonnet' -print | \
		xargs -n 1 -- $(JSONNET_FMT) -i

lint: build
	find . -name 'vendor' -prune -o -name '*.libsonnet' -print -o -name '*.jsonnet' -print | \
		while read f; do \
			$(JSONNET_FMT) "$$f" | diff -u "$$f" -; \
		done

	$(GO_TOOL) mixtool lint mixin.libsonnet

dashboards_out: mixin.libsonnet config.libsonnet $(wildcard dashboards/*)
	@mkdir -p dashboards_out
	jsonnet -J vendor -m dashboards_out dashboards.jsonnet

build: vendor
	$(GO_TOOL) mixtool generate alerts mixin.libsonnet > $(ALERTMANAGER_ALERTS)

clean:
	rm -rf $(ALERTMANAGER_ALERTS)
