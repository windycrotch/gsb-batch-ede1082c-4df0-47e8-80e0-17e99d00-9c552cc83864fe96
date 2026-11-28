all: armv6l armv7l

armv6l: pkged.go
	mkdir -p armv6l
	GOARCH=arm GOARM=6 GOOS=linux go build -v -o armv6l/berrymse -ldflags="-w -s"

armv7l: pkged.go
	mkdir -p armv7l
	GOARCH=arm GOARM=7 GOOS=linux go build -v -o armv7l/berrymse -ldflags="-w -s"

pkged.go: web/**
	pkger

# Build a runnable binary for the current (development) machine. On
# non-Linux hosts it uses the synthetic H.264 NAL source so the full
# websocket server and page can be exercised without a camera.
host:
	go build -v -o berrymse

# Run the test suite locally. The race detector catches any regression in
# the concurrent viewer registration/disconnect/reconnect paths.
test:
	go test -race -count=1 ./...

clean:
	rm -rf armv6l armv7l pkged.go berrymse

.PHONY: armv6l armv7l host test
.PHONY: clean
