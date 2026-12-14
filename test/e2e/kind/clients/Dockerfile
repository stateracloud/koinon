# syntax=docker/dockerfile:1.19@sha256:b6afd42430b15f2d2a4c5a02b919e98a525b785b1aaff16747d2f623364e39b6
# SPDX-License-Identifier: Apache-2.0
#
# The package clients of the kind e2e (issue #1748): the Substrate overlay of the harness image with pip, uv and
# curl added, so the agent environment story (test/e2e/environment_story_test.go, E9 to E11) runs the real
# clients through the gateway's egress listener. It is a test image only: no product image has these clients
# (harnesses/opencode/Dockerfile fails its build when pip, uv or ruff is present), and the harness contract
# suite runs against the overlay without this layer.
#
# Build: test/e2e/kind/images.sh clients (after test/e2e/kind/substrate.sh harness). OVERLAY is the overlay
# image in the local Docker daemon, which the caller names; it has no default. FETCH_BASE is the pinned
# harness-base-fetch digest of harnesses/opencode/Dockerfile, which images.sh reads and passes, so the layer and
# the harness share one pin. Each client is pinned:
#   pip 26.3.1 and uv 0.13.14 by the sha256 of their PyPI wheels (the digests PyPI lists for the files), and
#   curl by the FETCH_BASE digest: harness-base-fetch is the harness apt base with curl, from the same Ubuntu
#   snapshot as the base of the overlay. The layer copies curl and the libraries that it loads from there, so
#   the build makes no apt call and never reaches snapshot.ubuntu.com (harnesses/base/Dockerfile).
# Each version is at least three days old (ADR 0079).
# Re-pinning means new URLs, new digests and the version checks below.

# dockerfile-lint: allow=digest the caller passes the overlay that test/e2e/kind/substrate.sh built in this run
ARG OVERLAY
# dockerfile-lint: allow=digest the caller passes the FETCH_BASE digest pinned in harnesses/opencode/Dockerfile
ARG FETCH_BASE

# curl and every library that it loads (ldd), with their paths. The final stage adds only the libraries that the
# overlay does not have: both images come from one snapshot, so a library that the overlay has is the same file.
FROM ${FETCH_BASE} AS curl
# RUN uses dash, which has no pipefail: ldd writes a file that awk reads, so no step pipes into another.
RUN mkdir -p /out/usr/local/bin \
 && cp /usr/bin/curl /out/usr/local/bin/curl \
 && ldd /usr/bin/curl > /tmp/curl-ldd \
 && awk '$2 == "=>" && $3 ~ /^\// { print $3 }' /tmp/curl-ldd > /tmp/curl-libs \
 && while read -r lib; do mkdir -p "/out$(dirname "$lib")" && cp -L "$lib" "/out$lib" || exit 1; done < /tmp/curl-libs \
 && grep -q 'libcurl' /tmp/curl-ldd \
 && test -s /out/usr/local/bin/curl

FROM ${OVERLAY} AS clients-amd64
ADD --checksum=sha256:222c3d5907eabb564d7e8606c216b53765446a6564f9219aab46824d403f9110 \
    https://files.pythonhosted.org/packages/75/1a/e89bd3f11e9ae8097117db971572cedab08fa2c32c1bde46b2eda0be4ab8/uv-0.13.14-py3-none-musllinux_1_1_x86_64.whl /tmp/uv.whl

FROM ${OVERLAY} AS clients-arm64
ADD --checksum=sha256:98ca7cfb83b47c85dd565ff4f208d35abdfaca98c62ed71a49262108ee51b63d \
    https://files.pythonhosted.org/packages/10/56/4bd857dbb0509bccddf45c0ea741ed68e3b9614e45bb1ff4f15722e071f4/uv-0.13.14-py3-none-manylinux2014_aarch64.manylinux_2_17_aarch64.musllinux_1_1_aarch64.whl /tmp/uv.whl

ARG TARGETARCH
# hadolint reads a stage name with an ARG suffix as an untagged image; both are stages defined above, which hack/dockerfile-lint.sh accepts
# hadolint ignore=DL3006
FROM clients-${TARGETARCH}
ADD --checksum=sha256:5a08f47025d7d2502ca1434017098ba9ad26ab253cbfde8065aa4accc0d22afb \
    https://files.pythonhosted.org/packages/81/58/267b69da183283de67d6f1567dca30b7725f556a5a96451a096e426097e4/pip-26.3.1-py3-none-any.whl /tmp/pip-26.3.1-py3-none-any.whl
# The overlay runs as root (cmd/koinon-guest-launcher/Dockerfile), and this layer keeps its user; the build steps
# need root too.
# hadolint ignore=DL3002
USER root
COPY --from=curl /out /tmp/koinon-curl
# uv is the static binary of its wheel. pip installs itself from its own wheel, with no index; the system Python is
# marked as managed by apt (PEP 668), which the e2e layer overrides on purpose. curl and the libraries that the
# overlay lacks come from the curl stage; no step calls apt. RUN uses dash, which has no pipefail: no step pipes
# into another.
RUN unzip -j -o /tmp/uv.whl 'uv-0.13.14.data/scripts/uv' -d /usr/local/bin \
 && chmod 0755 /usr/local/bin/uv \
 && python3 /tmp/pip-26.3.1-py3-none-any.whl/pip install --no-index --no-cache-dir --break-system-packages --disable-pip-version-check \
      /tmp/pip-26.3.1-py3-none-any.whl \
 && rm -f /tmp/uv.whl /tmp/pip-26.3.1-py3-none-any.whl \
 && install -m 0755 /tmp/koinon-curl/usr/local/bin/curl /usr/local/bin/curl \
 && find /tmp/koinon-curl -type f -name '*.so*' -exec sh -c 'for lib; do \
      target=${lib#/tmp/koinon-curl}; [ -e "$target" ] || { mkdir -p "$(dirname "$target")" && cp "$lib" "$target"; }; \
    done' sh {} + \
 && rm -rf /tmp/koinon-curl \
 && ldconfig \
 && case "$(uv --version)" in "uv 0.13.14 "*) ;; *) exit 1 ;; esac \
 && python3 -c 'import pip, sys; sys.exit(pip.__version__ != "26.3.1")' \
 && pip --version >/dev/null \
 && case "$(curl --version)" in "curl 8.5.0 "*) ;; *) exit 1 ;; esac
