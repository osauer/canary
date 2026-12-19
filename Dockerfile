# The MCP listing image: `canary mcp` over stdio, for directories that build
# a server from the repository. `initialize` and `tools/list` answer from the binary alone; a
# tool call starts a daemon that finds no broker and returns an error.
# scripts/listing-image.sh builds and probes it.

# The Go version is the go line of go.mod; scripts/listing-binary_test.sh
# fails when the two differ.
FROM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The default build has no broker-write code. -buildvcs=false makes a clone
# and a git archive build the same binary.
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o /out/canary ./cmd/canary \
	&& mkdir -p /out/home /out/tmp \
	&& chmod 1777 /out/tmp

FROM scratch
COPY --from=build /out/canary /canary
COPY --from=build --chown=65532:65532 /out/home /home/canary
COPY --from=build /out/tmp /tmp
# The daemon a tool call starts keeps its state and socket under HOME.
ENV HOME=/home/canary
USER 65532:65532
ENTRYPOINT ["/canary", "mcp"]
