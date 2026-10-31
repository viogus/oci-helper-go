package handler

import "testing"

// TestShutdownIsIdempotentAndAuditAfterClose guards the shutdown ordering
// fixes: Shutdown may be called twice (HTTP server + test cleanup), and an
// audit call racing with shutdown must be dropped instead of panicking with
// "send on closed channel".
func TestShutdownIsIdempotentAndAuditAfterClose(t *testing.T) {
	srv, _, ts, cleanup := setupTestServer(t)
	defer cleanup()

	ts.Close()
	srv.Shutdown()

	// Second call must be a no-op, not a panic.
	srv.Shutdown()

	// A late producer (e.g. an in-flight background task) must be able to call
	// audit without panicking.
	srv.audit(0, "after-shutdown", "", nil)
}
