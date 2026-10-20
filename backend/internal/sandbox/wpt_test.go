package sandbox

// Web Platform Tests for the sandbox's web platform layer (web/): the WPT
// files for Streams, Encoding, DOM events and abort, and DOMException,
// vendored in testdata/wpt from github.com/web-platform-tests/wpt at
// a26422aab342 (BSD-3-Clause, testdata/wpt/LICENSE.md), each run in a real
// sandbox under testharness.js. Every failure must be listed, with why, in
// testdata/wpt/expectations.json, and nothing listed there may pass, so the
// list stays exactly the set of known gaps.
//
// Each file, its META scripts and testharness.js go in as separate scripts
// (EVAL frames), as a browser loads them, so each "use strict" applies to its
// own file.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"arclamp/internal/codec"
)

// wptFiles are the test files, as globs under testdata/wpt.
var wptFiles = []string{
	"streams/readable-streams/*.any.js",
	"streams/readable-byte-streams/*.any.js",
	"streams/writable-streams/*.any.js",
	"streams/transform-streams/*.any.js",
	"streams/piping/*.any.js",
	"streams/queuing-strategies.any.js",
	"encoding/*.any.js",
	"encoding/streams/*.any.js",
	"dom/abort/*.any.js",
	"dom/events/*.any.js",
	"webidl/ecmascript-binding/es-exceptions/*.any.js",
}

// wptVariant is the location.search a file runs with. Files split into
// subset variants for browser timeouts run whole ("").
var wptVariant = map[string]string{
	"encoding/single-byte-decoder.any.js": "?TextDecoder", // ?XMLHttpRequest needs XHR
}

const wptPreamble = `
globalThis.self = globalThis;
self.GLOBAL = { isWindow: function () { return false; }, isWorker: function () { return false; }, isShadowRealm: function () { return false; } };
self.location = { search: %q, href: "http://web-platform.test:8000/%s%s", pathname: "/%s", origin: "http://web-platform.test:8000", protocol: "http:", host: "web-platform.test:8000", hostname: "web-platform.test", port: "8000", hash: "" };
function update(prev, current_time, initial_time) { return { lights: [] }; }
`

const wptReporter = `
setup({ explicit_done: true });
add_result_callback(function (t) {
  __arclamp_log("WPT\t" + JSON.stringify({ name: t.name, status: t.status, message: t.message || "" }));
});
add_completion_callback(function (tests, h) {
  __arclamp_log("WPT-DONE\t" + JSON.stringify({ status: h.status, message: h.message || "" }));
});
`

type wptResult struct {
	Name    string `json:"name"`
	Status  int    `json:"status"`
	Message string `json:"message"`
}

var wptStatus = []string{"PASS", "FAIL", "TIMEOUT", "NOTRUN", "PRECONDITION_FAILED"}

var metaScript = regexp.MustCompile(`(?m)^// META: script=(\S+)`)

func TestWPT(t *testing.T) {
	root := "testdata/wpt"
	var expect map[string]map[string]string // file → test name ("*" = the file's harness) → why it fails
	raw, err := os.ReadFile(filepath.Join(root, "expectations.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &expect); err != nil {
		t.Fatal(err)
	}
	for file, tests := range expect {
		for name, why := range tests {
			if strings.TrimSpace(why) == "" {
				t.Errorf("expectations.json: %s: %q has no reason", file, name)
			}
		}
	}
	harness, err := os.ReadFile(filepath.Join(root, "resources/testharness.js"))
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, g := range wptFiles {
		m, _ := filepath.Glob(filepath.Join(root, g))
		for _, f := range m {
			files = append(files, filepath.ToSlash(strings.TrimPrefix(f, root+string(filepath.Separator))))
		}
	}
	passed, total := 0, 0
	for _, file := range files {
		file := file
		t.Run(file, func(t *testing.T) {
			results, harnessErr := runWPTFile(t, root, file, string(harness))
			want := expect[file]
			seen := map[string]bool{}
			if harnessErr != "" {
				seen["*"] = true
				if _, ok := want["*"]; !ok {
					t.Errorf("harness: %s", harnessErr)
				}
			}
			for _, r := range results {
				total++
				if r.Status == 0 {
					passed++
					if why, ok := want[r.Name]; ok {
						t.Errorf("passes but expectations.json lists it as failing (%s): %q", why, r.Name)
					}
					continue
				}
				seen[r.Name] = true
				if _, ok := want[r.Name]; !ok {
					t.Errorf("%s: %q: %s", wptStatus[r.Status], r.Name, r.Message)
				}
			}
			for name, why := range want {
				if !seen[name] && name != "*" {
					t.Errorf("expectations.json lists %q (%s), which didn't run", name, why)
				}
			}
		})
	}
	t.Logf("WPT: %d of %d subtests pass across %d files", passed, total, len(files))
}

// runWPTFile runs one WPT file in a fresh sandbox and returns its subtest
// results, and the harness's error if it didn't complete cleanly.
func runWPTFile(t *testing.T, root, file, harness string) ([]wptResult, string) {
	src, err := os.ReadFile(filepath.Join(root, file))
	if err != nil {
		t.Fatal(err)
	}
	variant := wptVariant[file]
	shader := readRealPrelude(t) + fmt.Sprintf(wptPreamble, variant, file, variant, file)
	// Browsers give a script as long as it takes; a big file registers
	// thousands of subtests in one go, far past the 100 ms a shader gets.
	br, inW, outR, done, _, logs, _ := newSandboxWith(t, shader, func(r *Runner) { r.jsDeadline = 30 * time.Second })
	defer inW.Close()
	defer outR.Close()

	scripts := []string{harness, wptReporter}
	for _, m := range metaScript.FindAllStringSubmatch(string(src), -1) {
		p := m[1]
		if strings.HasPrefix(p, "/") {
			p = p[1:]
		} else {
			p = filepath.ToSlash(filepath.Join(filepath.Dir(file), p))
		}
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatalf("META script %s: %v", p, err)
		}
		scripts = append(scripts, string(b))
	}
	scripts = append(scripts, string(src), "done();")

	var results []wptResult
	harnessErr := ""
	for i, s := range scripts {
		sendEval(t, inW, uint32(i+1), s)
	}
	collect := func(m string) bool {
		switch {
		case strings.HasPrefix(m, "WPT\t"):
			var r wptResult
			_ = json.Unmarshal([]byte(m[4:]), &r)
			results = append(results, r)
		case strings.HasPrefix(m, "WPT-DONE\t"):
			var h struct {
				Status  int    `json:"status"`
				Message string `json:"message"`
			}
			_ = json.Unmarshal([]byte(m[9:]), &h)
			if h.Status != 0 && harnessErr == "" {
				harnessErr = []string{"OK", "ERROR", "TIMEOUT", "PRECONDITION_FAILED"}[h.Status] + ": " + h.Message
			}
			return true
		}
		return false
	}
	for _, m := range *logs {
		if collect(m) {
			return results, harnessErr
		}
	}
	frames := make(chan codec.Frame)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(frames)
		for {
			f, err := codec.ReadFrame(br)
			if err != nil {
				return
			}
			select {
			case frames <- f:
			case <-stop:
				return
			}
		}
	}()
	deadline := time.After(60 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				return results, "the sandbox exited before the harness completed"
			}
			switch f.Type {
			case codec.TypeLog:
				if collect(string(f.Payload)) {
					return results, harnessErr
				}
			case codec.TypeEvalResp:
				_, flags, msg, _ := codec.ParseEvalResp(f.Payload)
				if flags&codec.EvalOK == 0 && harnessErr == "" {
					harnessErr = "script error: " + msg
				}
			}
		case <-done:
			return results, "the sandbox exited before the harness completed"
		case <-deadline:
			return results, "TIMEOUT: no completion after 60 s"
		}
	}
}
