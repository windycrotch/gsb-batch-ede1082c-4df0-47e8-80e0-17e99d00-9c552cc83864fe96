# End-to-end acceptance harness

These scripts exercise the real `restreamer` entry points (`server` and
`download`) against a local, fault-injecting HLS origin, and compare the fixed
build with a baseline build of the original code.

They are not Go tests; they launch the built binary as a subprocess and talk to
it over real sockets/HTTP.

## Usage

```
# build the fixed binary
go build -o testdata/e2e/restreamer-fixed ./cmd/restreamer

# build a baseline binary from the unmodified source (optional, for comparison)
git stash            # or check out the original commit in a separate worktree
go build -o testdata/e2e/restreamer-baseline ./cmd/restreamer
git stash pop

python -I testdata/e2e/drive.py
```

`drive.py` requires both binaries to be present in `testdata/e2e/`. It prints
one verdict line per (scenario, build) pair.

## Scenarios

| name       | what it checks                                                        |
|------------|-----------------------------------------------------------------------|
| `seg5xx`   | a segment that always returns 500 → session must fail after a bounded retry budget, healthy bytes still written |
| `key5xx`   | an AES key request that always returns 500 → session must fail after a bounded retry budget, no bytes written |
| `badkey`   | a playlist declaring `METHOD=SAMPLE-AES` → session must fail with an explicit error and write no plaintext |
| `server-5xx` | the same persistent 5xx observed through the real `/stream-id` HTTP route → client must not stall |
| `switch`   | master playlist variant switch to a lower media-sequence baseline → the new variant's segments must be written exactly once |

The baseline build is expected to *fail* the `switch` scenario (it drops the
low-baseline variant's segments) and to *hang* the 5xx scenarios; those
outcomes are the reproduced defects. The fixed build must pass every scenario.

The origin keeps a JSONL log of every upstream request so the driver can assert
on exactly which playlist/key/segment requests were made.
