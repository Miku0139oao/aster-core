# Local changes to smux

Source: `github.com/metacubex/smux` at `d0c8756d3141` (MIT, see `LICENSE`).

- `session.go`: a write that times out or is interrupted by closing the session no longer leaves the caller's buffer in use. Each frame is copied into the send buffer of the session, which replaces the vectorised write.
- `payload_test.go`: test for the change above.

The upstream tests, README and images are not included. Remove this directory and the `replace` lines in `go.mod` and `test/go.mod` once upstream has an equivalent fix.
