# Shared by ui/app and ui/mantine-ui. Set DOCKER=docker or DOCKER=podman to run
# npm and npx in UI_BUILD_IMAGE instead of on the host.
DOCKER              ?=
UI_BUILD_IMAGE      ?= quay.io/prometheus/golang-builder:1.27-base #  Derived from ../.promu.yml.
# Extra CA bundle for the container.
# Defaults to the host's bundle when the host declares one.
CA_BUNDLE           ?= $(SSL_CERT_FILE)
# Elm package cache, shared with the container so builds work offline.
ELM_HOME            ?= $(HOME)/.elm

# Mount ui/ rather than the current directory: the Mantine build writes to
# ui/app/dist/mantine.
UI_DIR := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))

ifeq ($(DOCKER),podman)
  # Map the host user into the container so files are not root-owned.
  USER_ARGS = --userns=keep-id --user $(shell id -u):$(shell id -g)
else
  USER_ARGS = --user $(shell id -u):$(shell id -g)
endif

ifeq ($(DOCKER),)
  NPM = npm
  NPX = npx
else
  # The bundle is mounted into the system store so that non-Node tools (the
  # Elm compiler is a Haskell binary) pick it up too.
  CA_BUNDLE_ARGS = $(if $(CA_BUNDLE),--volume $(CA_BUNDLE):/etc/ssl/certs/ca-certificates.crt:ro \
    --env NODE_EXTRA_CA_CERTS=/etc/ssl/certs/ca-certificates.crt)
  # Create the cache on the host so the runtime does not create it root-owned.
  $(shell mkdir -p "$(ELM_HOME)")
  DOCKER_RUN = $(DOCKER) run --rm -i \
    --entrypoint "" \
    -v "$(UI_DIR):/ui" \
    -w /ui/$(notdir $(CURDIR)) \
    -v "$(ELM_HOME):/tmp/.elm" \
    --env ELM_HOME=/tmp/.elm \
    $(USER_ARGS) \
    --env HOME=/tmp \
    $(CA_BUNDLE_ARGS) \
    $(UI_BUILD_IMAGE)
  NPM = $(DOCKER_RUN) npm
  NPX = $(DOCKER_RUN) npx
endif
