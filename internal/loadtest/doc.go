// Package loadtest measures the gateway under concurrent streamed load. Its
// only code is a test behind the "load" build tag, run by `make load`; it is
// not part of `make check`.
//
// The gateway runs as a child process (the test binary re-executed), so its
// peak memory is its own. A stand-in backend in the parent streams tokens at
// a fixed rate. At each level of concurrency the same number of requests is
// sent once directly to the stand-in and once through the gateway (half
// passed through, half translated), and the table shows the time the gateway
// adds: to the first byte and in total, median and 99th percentile.
package loadtest
