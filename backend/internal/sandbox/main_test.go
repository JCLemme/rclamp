package sandbox

import (
	"os"
	"testing"

	v8 "github.com/tommie/v8go"
)

// TestMain runs the package's tests with V8's gc() exposed, so a test can
// collect garbage when what survives a collection is the point (and WPT's
// garbageCollect() really collects).
func TestMain(m *testing.M) {
	v8.SetFlags("--expose-gc")
	os.Exit(m.Run())
}
