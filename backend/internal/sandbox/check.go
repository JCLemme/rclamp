package sandbox

// v8go API import required for isolate usage.
import v8 "github.com/tommie/v8go"

// Check compiles `source` (prelude + shader) on a fresh isolate without
// running it. Used by the orchestrator's write-time --check validation
// (§10.1). Returns a JSError on failure.
func Check(source string) error {
	iso := v8.NewIsolate()
	defer iso.Dispose()
	_, err := iso.CompileUnboundScript(source, "check", v8.CompileOptions{})
	return err
}
