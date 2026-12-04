package sandbox

// A stand-in for wptserve, the Web Platform Tests' server, for the vendored
// fetch tests: the files under testdata/wpt (with their .headers files and
// the header() pipe), Go versions of the Python handlers the tests call, and
// the stash those share. It listens on two HTTP and two HTTPS ports, all on
// loopback under *.localhost names, so the tests' "remote" origins are
// distinct origins too.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type wptServer struct {
	root  string
	http  [2]*httptest.Server
	https [2]*httptest.Server

	mu    sync.Mutex
	stash map[string]any // "dir|key" → value
}

// startWPTServer starts the servers and points the sandbox's fetch clients at
// them for the rest of the test: *.localhost resolves to loopback, and their
// certificate is trusted.
func startWPTServer(t *testing.T, root string) *wptServer {
	s := &wptServer{root: root, stash: map[string]any{}}
	cert := selfSignedCert(t)
	for i := range s.http {
		hs := httptest.NewUnstartedServer(s)
		hs.Listener = recordingListener{hs.Listener}
		hs.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
			if rc, ok := c.(*recordingConn); ok {
				return context.WithValue(ctx, rawConnKey{}, rc)
			}
			return ctx
		}
		hs.Start()
		s.http[i] = hs
		ts := httptest.NewUnstartedServer(s)
		ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		ts.StartTLS()
		s.https[i] = ts
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert.Leaf)
	saved, savedFresh := fetchClient, freshFetchClient
	fetchClient = &http.Client{Transport: wptTransport(pool, false), CheckRedirect: noRedirects}
	freshFetchClient = &http.Client{Transport: wptTransport(pool, true), CheckRedirect: noRedirects}
	t.Cleanup(func() {
		fetchClient, freshFetchClient = saved, savedFresh
		for i := range s.http {
			s.http[i].CloseClientConnections()
			s.https[i].CloseClientConnections()
			s.http[i].Close()
			s.https[i].Close()
		}
	})
	return s
}

func wptTransport(pool *x509.CertPool, fresh bool) *http.Transport {
	t := newFetchTransport(fresh)
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
			addr = net.JoinHostPort("127.0.0.1", port)
		}
		return dial(ctx, "tcp4", addr)
	}
	t.TLSClientConfig = &tls.Config{RootCAs: pool}
	return t
}

func selfSignedCert(t *testing.T) tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost", "*.localhost", "*.notsamesite.localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:         true,

		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// recordingListener's connections keep every byte they read, so a handler
// can see a request's head as sent (echo-headers.py), case and all.
type recordingListener struct{ net.Listener }

func (l recordingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &recordingConn{Conn: c}, nil
}

type recordingConn struct {
	net.Conn
	mu  sync.Mutex
	buf []byte
}

func (c *recordingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	c.buf = append(c.buf, p[:n]...)
	c.mu.Unlock()
	return n, err
}

type rawConnKey struct{}

// rawHeaders is the header lines of r as they arrived, or "".
func rawHeaders(r *http.Request) string {
	rc, ok := r.Context().Value(rawConnKey{}).(*recordingConn)
	if !ok {
		return ""
	}
	rc.mu.Lock()
	raw := string(rc.buf)
	rc.mu.Unlock()
	start := strings.LastIndex(raw, r.Method+" "+r.RequestURI+" ")
	if start < 0 {
		return ""
	}
	head, _, _ := strings.Cut(raw[start:], "\r\n\r\n")
	_, lines, _ := strings.Cut(head, "\r\n")
	return strings.ReplaceAll(lines, "\r\n", "\n") + "\n"
}

func port(ts *httptest.Server) string {
	_, p, _ := net.SplitHostPort(ts.Listener.Addr().String())
	return p
}

// origin is the test page's own origin.
func (s *wptServer) origin() string { return "http://localhost:" + port(s.http[0]) }

// substitute fills a .sub. file's wptserve template: hosts, domains, ports.
var subRe = regexp.MustCompile(`\{\{([^}]*)\}\}`)

func (s *wptServer) substitute(src string) string {
	return subRe.ReplaceAllStringFunc(src, func(m string) string {
		key := m[2 : len(m)-2]
		switch {
		case key == "host":
			return "localhost"
		case key == "ports[http][0]":
			return port(s.http[0])
		case key == "ports[http][1]":
			return port(s.http[1])
		case key == "ports[https][0]":
			return port(s.https[0])
		case key == "ports[https][1]":
			return port(s.https[1])
		case strings.HasPrefix(key, "domains[") && strings.HasSuffix(key, "]"):
			sub := key[len("domains[") : len(key)-1]
			if sub == "" {
				return "localhost"
			}
			return sub + ".localhost"
		case key == "hosts[alt][]":
			return "notsamesite.localhost"
		case strings.HasPrefix(key, "hosts[alt][") && strings.HasSuffix(key, "]"):
			return key[len("hosts[alt]["):len(key)-1] + ".notsamesite.localhost"
		case key == "location[host]":
			return "localhost:" + port(s.http[0])
		}
		return m
	})
}

// placeholders puts the template's names back for the server's ports in a
// test name, which some tests build from URLs, so expectations.json can name
// the test whatever ports this run got.
func (s *wptServer) placeholders(name string) string {
	for i := range s.http {
		name = strings.ReplaceAll(name, ":"+port(s.http[i])+"/", fmt.Sprintf(":{{ports[http][%d]}}/", i))
		name = strings.ReplaceAll(name, ":"+port(s.https[i])+"/", fmt.Sprintf(":{{ports[https][%d]}}/", i))
	}
	return name
}

func (s *wptServer) stashPut(dir, key string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stash[dir+"|"+key] = v
}

func (s *wptServer) stashTake(dir, key string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.stash[dir+"|"+key]
	delete(s.stash, dir+"|"+key)
	return v
}

// first is request.GET.first(name, def).
func first(r *http.Request, name, def string) string {
	if vs, ok := r.URL.Query()[name]; ok && len(vs) > 0 {
		return vs[0]
	}
	return def
}

func has(r *http.Request, name string) bool {
	_, ok := r.URL.Query()[name]
	return ok
}

// reqHeader is wptserve's request.headers.get(name): every value, joined.
func reqHeader(r *http.Request, name string) (string, bool) {
	switch strings.ToLower(name) {
	case "host":
		return r.Host, true
	case "content-length":
		if v := r.Header.Get("Content-Length"); v != "" {
			return v, true
		}
		if r.ContentLength > 0 {
			return strconv.FormatInt(r.ContentLength, 10), true
		}
		return "", false
	case "transfer-encoding":
		if len(r.TransferEncoding) > 0 {
			return strings.Join(r.TransferEncoding, ", "), true
		}
	}
	vs := r.Header.Values(name)
	if len(vs) == 0 {
		return "", false
	}
	return strings.Join(vs, ", "), true
}

func headerOr(r *http.Request, name, def string) string {
	if v, ok := reqHeader(r, name); ok {
		return v
	}
	return def
}

// rawResponse writes a whole HTTP/1.1 response by hand, for a reason phrase
// or framing net/http won't produce.
func rawResponse(w http.ResponseWriter, head string, headers [][2]string, body []byte) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprintf(buf, "HTTP/1.1 %s\r\n", head)
	for _, h := range headers {
		fmt.Fprintf(buf, "%s: %s\r\n", h[0], h[1])
	}
	fmt.Fprintf(buf, "Content-Length: %d\r\nConnection: close\r\n\r\n", len(body))
	buf.Write(body)
	buf.Flush()
}

func (s *wptServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	dir := path.Dir(p) + "/"
	switch path.Base(p) {
	case "redirect.py":
		if dir == "/common/" {
			s.commonRedirect(w, r)
		} else {
			s.redirect(w, r)
		}
	case "inspect-headers.py":
		inspectHeaders(w, r)
	case "status.py":
		code, _ := strconv.Atoi(first(r, "code", "200"))
		rawResponse(w, fmt.Sprintf("%d %s", code, first(r, "text", "OMG")),
			[][2]string{{"Content-Type", first(r, "type", "")}, {"X-Request-Method", r.Method}},
			[]byte(first(r, "content", "")))
	case "method.py":
		body, _ := io.ReadAll(r.Body)
		if has(r, "cors") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		w.Header().Set("x-request-method", r.Method)
		for _, h := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Content-Language", "Content-Location"} {
			w.Header().Set("x-request-"+strings.ToLower(h), headerOr(r, h, "NO"))
		}
		w.Write(body)
	case "echo-content.py", "echo-content-escaped.py":
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Request-Method", r.Method)
		w.Header().Set("X-Request-Content-Length", headerOr(r, "Content-Length", "NO"))
		w.Header().Set("X-Request-Content-Type", headerOr(r, "Content-Type", "NO"))
		if path.Base(p) == "echo-content.py" {
			w.Header().Set("Content-Type", "text/plain")
			w.Write(body)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		var out strings.Builder
		for _, b := range body {
			switch {
			case b < 0x20 || b >= 0x7F:
				fmt.Fprintf(&out, "\\x%02x", b)
			case b == '\\':
				out.WriteString("\\\\")
			default:
				out.WriteByte(b)
			}
		}
		io.WriteString(w, strings.ReplaceAll(out.String(), "\\x0d\\x0a", "\r\n"))
	case "trickle.py":
		io.Copy(io.Discard, r.Body)
		ms, _ := strconv.ParseFloat(first(r, "ms", "500"), 64)
		count, _ := strconv.Atoi(first(r, "count", "50"))
		delay := time.Duration(ms * float64(time.Millisecond))
		time.Sleep(delay)
		if !has(r, "notype") {
			w.Header().Set("Content-type", "text/plain")
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		time.Sleep(delay)
		for i := 0; i < count; i++ {
			if _, err := io.WriteString(w, "TEST_TRICKLE\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(delay)
		}
	case "bad-chunk-encoding.py":
		ms, _ := strconv.ParseFloat(first(r, "ms", "1000"), 64)
		count, _ := strconv.Atoi(first(r, "count", "50"))
		delay := time.Duration(ms * float64(time.Millisecond))
		time.Sleep(delay)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		buf.WriteString("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
		buf.Flush()
		time.Sleep(delay)
		for i := 0; i < count; i++ {
			buf.WriteString("a\r\nTEST_CHUNK\r\n")
			if buf.Flush() != nil {
				return
			}
			time.Sleep(delay)
		}
		buf.WriteString("garbage")
		buf.Flush()
	case "infinite-slow-response.py":
		s.infiniteSlowResponse(w, r, dir)
	case "stash-put.py":
		if r.Method == "OPTIONS" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			io.WriteString(w, "done")
			return
		}
		if !has(r, "disallow_cross_origin") {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		s.stashPut(dir, first(r, "key", ""), first(r, "value", ""))
		io.WriteString(w, "done")
	case "stash-take.py":
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(s.stashTake(dir, first(r, "key", "")))
		w.Write(b)
	case "clean-stash.py":
		if s.stashTake(p, first(r, "token", "")) != nil {
			io.WriteString(w, "1")
		} else {
			io.WriteString(w, "0")
		}
	case "redirect-empty-location.py":
		w.Header()["Location"] = []string{""}
		w.WriteHeader(302)
	case "echo-header-bytes.py":
		w.Header().Set("content-type", "text/plain")
		var lines []string
		for _, h := range strings.Split(first(r, "headers", ""), "|") {
			lines = append(lines, h+": "+hex.EncodeToString([]byte(headerOr(r, h, ""))))
		}
		io.WriteString(w, strings.Join(lines, "\n"))
	case "authentication.py":
		if u, pw, ok := r.BasicAuth(); ok && u == "user" && pw == "password" {
			io.WriteString(w, "Authentication done")
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="`+first(r, "realm", "test")+`"`)
		w.WriteHeader(401)
		io.WriteString(w, "Please login with credentials 'user' and 'password'")
	case "cache.py":
		if r.Header.Get("If-None-Match") == `"123abc"` {
			w.Header().Set("X-HTTP-STATUS", "304")
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", `"123abc"`)
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "lorem ipsum dolor sit amet")
	case "echo-headers.py":
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Connection", "close")
		io.WriteString(w, rawHeaders(r))
	case "network-partition-key.py":
		s.networkPartitionKey(w, r)
	case "parse-headers.py":
		if has(r, "my-custom-header") {
			w.Header().Set("My-Custom-Header", first(r, "my-custom-header", ""))
		}
	default:
		s.static(w, r)
	}
}

// networkPartitionKey is fetch/connection-pool/resources/network-partition-key.py,
// its check_partition and clean_up dispatches: it counts a test's requests,
// and the connections they came on.
func (s *wptServer) networkPartitionKey(w http.ResponseWriter, r *http.Request) {
	type state struct {
		failed          bool
		requests, conns int
		keys            map[string]string
	}
	w.Header().Set("Cache-Control", "no-store")
	dispatch, uuid, pid := first(r, "dispatch", ""), first(r, "uuid", ""), first(r, "partition_id", "")
	reply := func(code int, body string) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
	if dispatch == "" || uuid == "" || pid == "" {
		reply(404, "Invalid query parameters")
		return
	}
	requests, conns, failed := 0, 0, false
	if first(r, "nocheck_partition", "") != "True" {
		s.mu.Lock()
		st, _ := s.stash["npk|"+uuid].(*state)
		if st == nil {
			st = &state{keys: map[string]string{}}
		}
		st.requests++
		requests = st.requests
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		key := r.RemoteAddr + "|" + local.String()
		if prev, ok := st.keys[key]; ok {
			if prev != pid {
				st.failed = true
			}
		} else {
			st.conns++
			conns = st.conns
		}
		st.keys[key] = pid
		failed = st.failed
		s.stash["npk|"+uuid] = st
		s.mu.Unlock()
	}
	if o := r.Header.Get("Origin"); o != "" {
		w.Header().Set("Access-Control-Allow-Origin", o)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
	}
	switch dispatch {
	case "check_partition":
		code, _ := strconv.Atoi(first(r, "status", "200"))
		if failed {
			reply(code, "Multiple partition IDs used on a socket")
			return
		}
		body := "ok"
		if has(r, "addcounter") {
			body += fmt.Sprintf(". Request was sent %d times. %d connections were created.", requests, conns)
		}
		reply(code, body)
	case "clean_up":
		s.stashTake("npk", uuid)
		reply(200, "cleanup complete")
	default:
		reply(404, "Unrecognized dispatch parameter: "+dispatch)
	}
}

// redirect is fetch/api/resources/redirect.py.
func (s *wptServer) redirect(w http.ResponseWriter, r *http.Request) {
	type state struct {
		Count     int
		Preflight string
	}
	st := &state{Preflight: "0"}
	h := w.Header()
	h.Set("Content-Type", "text/plain")
	h.Set("Cache-Control", "no-cache")
	h.Set("Pragma", "no-cache")
	if o := r.Header.Get("Origin"); o != "" {
		h.Set("Access-Control-Allow-Origin", o)
		h.Set("Access-Control-Allow-Credentials", "true")
	} else {
		h.Set("Access-Control-Allow-Origin", "*")
	}
	const dir = "/fetch/api/resources/redirect.py"
	token := first(r, "token", "")
	if token != "" {
		if v, ok := s.stashTake(dir, token).(*state); ok {
			st = v
		}
	}
	if r.Method == "OPTIONS" {
		if has(r, "allow_headers") {
			h.Set("Access-Control-Allow-Headers", first(r, "allow_headers", ""))
		}
		st.Preflight = "1"
		if !has(r, "redirect_preflight") {
			if token != "" {
				s.stashPut(dir, token, st)
			}
			w.WriteHeader(200)
			return
		}
	}
	status := 302
	if has(r, "redirect_status") {
		status, _ = strconv.Atoi(first(r, "redirect_status", ""))
	} else if r.Method == "POST" {
		body, _ := io.ReadAll(r.Body)
		if q, err := url.ParseQuery(string(body)); err == nil && q.Get("redirect_status") != "" {
			status, _ = strconv.Atoi(q.Get("redirect_status"))
		}
	}
	st.Count++
	if has(r, "location") {
		loc := first(r, "location", "")
		if !has(r, "simple") {
			u, err := url.Parse(loc)
			if err == nil && (u.Scheme == "" || u.Scheme == "http" || u.Scheme == "https") {
				if strings.Contains(loc, "?") {
					loc += "&"
				} else {
					loc += "?"
				}
				var params []string
				seen := map[string]bool{}
				for _, kv := range strings.Split(r.URL.RawQuery, "&") {
					k, _, _ := strings.Cut(kv, "=")
					k, _ = url.QueryUnescape(k)
					if k == "" || seen[k] {
						continue
					}
					seen[k] = true
					params = append(params, url.QueryEscape(k)+"="+url.QueryEscape(first(r, k, "")))
				}
				loc += strings.Join(params, "&") + "&count=" + strconv.Itoa(st.Count)
			}
		}
		h["Location"] = []string{loc}
	}
	if has(r, "redirect_referrerpolicy") {
		h.Set("Referrer-Policy", first(r, "redirect_referrerpolicy", ""))
	}
	if has(r, "delay") {
		ms, _ := strconv.ParseFloat(first(r, "delay", "0"), 64)
		time.Sleep(time.Duration(ms * float64(time.Millisecond)))
	}
	if token != "" {
		s.stashPut(dir, token, st)
		if has(r, "max_count") {
			max, _ := strconv.Atoi(first(r, "max_count", ""))
			if st.Count > max {
				for _, k := range []string{"Location", "Content-Type", "Cache-Control", "Pragma"} {
					h.Del(k)
				}
				io.WriteString(w, strconv.Itoa(st.Count-1))
				return
			}
		}
	}
	w.WriteHeader(status)
}

// commonRedirect is common/redirect.py.
func (s *wptServer) commonRedirect(w http.ResponseWriter, r *http.Request) {
	status := 302
	if v, err := strconv.Atoi(first(r, "status", "")); err == nil {
		status = v
	}
	w.Header()["Location"] = []string{first(r, "location", "")}
	if has(r, "enable-cors") {
		if o := r.Header.Get("Origin"); o != "" {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Access-Control-Allow-Origin", o)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
	}
	w.WriteHeader(status)
}

func inspectHeaders(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	var checked []string
	if has(r, "headers") {
		checked = strings.Split(first(r, "headers", ""), "|")
		for _, name := range checked {
			if v, ok := reqHeader(r, name); ok {
				h["x-request-"+name] = []string{v}
			}
		}
	}
	if has(r, "cors") {
		if o := r.Header.Get("Origin"); o != "" {
			h.Set("Access-Control-Allow-Origin", o)
		} else {
			h.Set("Access-Control-Allow-Origin", "*")
		}
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Set("Access-Control-Allow-Methods", "GET, POST, HEAD")
		var exposed []string
		for _, c := range checked {
			exposed = append(exposed, "x-request-"+c)
		}
		h.Set("Access-Control-Expose-Headers", strings.Join(exposed, ", "))
	}
	h.Set("content-type", "text/plain")
}

func (s *wptServer) infiniteSlowResponse(w http.ResponseWriter, r *http.Request, dir string) {
	stateKey, abortKey := first(r, "stateKey", ""), first(r, "abortKey", "")
	write := func(key, v string) {
		s.stashTake(dir, key)
		s.stashPut(dir, key, v)
	}
	if stateKey != "" {
		write(stateKey, "open")
	}
	w.Header().Set("Content-type", "text/plain")
	w.WriteHeader(200)
	io.WriteString(w, strings.Repeat(".", 2048))
	w.(http.Flusher).Flush()
	for {
		if _, err := io.WriteString(w, "."); err != nil {
			break
		}
		w.(http.Flusher).Flush()
		if abortKey != "" && s.stashTake(dir, abortKey) != nil {
			break
		}
		if r.Context().Err() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stateKey != "" {
		write(stateKey, "closed")
	}
}

var pipeHeader = regexp.MustCompile(`header\(([^,]*),([^)]*)\)`)

// static serves a file, with its .headers file's headers and the header()
// pipe's, substituting a .sub. file's template.
func (s *wptServer) static(w http.ResponseWriter, r *http.Request) {
	file := filepath.Join(s.root, filepath.FromSlash(strings.TrimPrefix(path.Clean(r.URL.Path), "/")))
	b, err := os.ReadFile(file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if strings.Contains(filepath.Base(file), ".sub.") {
		b = []byte(s.substitute(string(b)))
	}
	if filepath.Ext(file) == ".asis" {
		// The whole response, as it is.
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		buf.Write(b)
		buf.Flush()
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(file))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	if hb, err := os.ReadFile(file + ".headers"); err == nil {
		sc := bufio.NewScanner(strings.NewReader(string(hb)))
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), ":"); ok {
				w.Header().Add(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		}
	}
	for _, m := range pipeHeader.FindAllStringSubmatch(first(r, "pipe", ""), -1) {
		w.Header().Set(m[1], m[2])
	}
	w.Write(b)
}
