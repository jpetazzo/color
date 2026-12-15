package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func get(handler http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest("GET", "/", nil))
	return w
}

func TestLimit(t *testing.T) {
	duration, interval = 300*time.Millisecond, 50*time.Millisecond
	serving, queue = make(chan struct{}, 1), make(chan struct{}, 1)
	completed, rejected = 0, 0
	if code := get(readyz).Code; code != 200 {
		t.Errorf("idle: /readyz returned %d", code)
	}
	// One request gets served, one gets queued, one gets rejected.
	codes := make(chan int, 3)
	for i := 0; i < 3; i++ {
		go func() { codes <- get(defaultHandler).Code }()
	}
	if code := <-codes; code != 503 {
		t.Errorf("extra request: got %d", code)
	}
	if len(serving) != 1 || len(queue) != 1 {
		t.Errorf("serving %d, queued %d", len(serving), len(queue))
	}
	if code := get(readyz).Code; code != 503 {
		t.Errorf("busy: /readyz returned %d", code)
	}
	if a, b := <-codes, <-codes; a != 200 || b != 200 {
		t.Errorf("served and queued requests: got %d and %d", a, b)
	}
	if len(serving) != 0 || len(queue) != 0 || completed != 2 || rejected != 1 {
		t.Errorf("at the end: serving %d, queued %d, completed %d, rejected %d", len(serving), len(queue), completed, rejected)
	}
}

func TestProgress(t *testing.T) {
	duration, interval = 300*time.Millisecond, 50*time.Millisecond
	body := get(serve).Body.String()
	if n := strings.Count(body, "<p "); n < 3 {
		t.Errorf("unexpected progress output: %q", body)
	}
	identity, waiting, done := strings.Index(body, "serving /"), strings.Index(body, "⏳"), strings.Index(body, "✅ 0.3/0.3s\n")
	if identity < 0 || waiting < identity || done < strings.LastIndex(body, "⏳") {
		t.Errorf("unexpected output: %q", body)
	}
}

// Run the real server in a subprocess, since it's supposed to exit.
func TestMain(m *testing.M) {
	if os.Getenv("RUN_SERVER") != "" {
		main()
	}
	os.Exit(m.Run())
}

func TestSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, behavior := range []string{"exit", "ignore", "drain"} {
			t.Run(behavior+"/"+sig.String(), func(t *testing.T) { testSignal(t, sig, behavior) })
		}
	}
}

// startServer returns the server's address, its process, and a channel
// that gets the result of the process when it exits.
func startServer(t *testing.T, env ...string) (string, *os.Process, chan error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	listener.Close()

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "RUN_SERVER=1", "GORACE=atexit_sleep_ms=0", "PORT="+port,
		"REQUEST_DURATION=600ms", "CONCURRENCY_LIMIT=1", "QUEUE_LENGTH=max")
	cmd.Env = append(cmd.Env, env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// This also leaves an idle keep-alive connection, which shouldn't block draining.
	for i := 0; ; i++ {
		if resp, err := http.Get("http://" + addr + "/alivez"); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			break
		} else if i == 100 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	return addr, cmd.Process, exited
}

func testSignal(t *testing.T, sig syscall.Signal, behavior string) {
	addr, process, exited := startServer(t, "SIGNAL_BEHAVIOR="+behavior)
	url := "http://" + addr

	// One request before the signal, one after (which gets queued).
	complete := make(chan bool, 2)
	request := func() {
		resp, err := http.Get(url)
		if err != nil {
			complete <- false
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		complete <- err == nil && strings.Contains(string(body), "</html>")
	}
	go request()
	time.Sleep(200 * time.Millisecond)
	process.Signal(sig)
	time.Sleep(100 * time.Millisecond)
	go request()
	for i := 0; i < 2; i++ {
		if ok := <-complete; ok != (behavior != "exit") {
			t.Errorf("request %d: complete=%v", i, ok)
		}
	}

	select {
	case err := <-exited:
		if behavior == "ignore" || (behavior == "drain") != (err == nil) {
			t.Errorf("server exited: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		if behavior != "ignore" {
			t.Error("server is still running")
		}
	}
}

func TestDrainKeepalive(t *testing.T) {
	for _, keepalive := range []string{"keep-open", "close-idle", "close-after-response"} {
		t.Run(keepalive, func(t *testing.T) { testDrainKeepalive(t, keepalive) })
	}
}

func testDrainKeepalive(t *testing.T, keepalive string) {
	addr, process, exited := startServer(t, "SIGNAL_BEHAVIOR=drain", "DRAIN_KEEPALIVE_STRATEGY="+keepalive)
	// Use raw connections, because http.Client transparently reconnects.
	dial := func() (net.Conn, *bufio.Reader) {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn, bufio.NewReader(conn)
	}
	send := func(conn net.Conn, path string) {
		io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: test\r\n\r\n")
	}
	// Read a full response, and check if it has "Connection: close".
	expect := func(name string, reader *bufio.Reader, close bool) {
		t.Helper()
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.Close != close {
			t.Errorf("%s: close=%v, err=%v", name, resp.Close, err)
		}
	}
	expectEOF := func(name string, reader *bufio.Reader) {
		t.Helper()
		if _, err := reader.ReadByte(); err != io.EOF {
			t.Errorf("%s: expected EOF, got %v", name, err)
		}
	}

	idle, idleReader := dial()
	send(idle, "/alivez")
	expect("before signal", idleReader, false)
	active, activeReader := dial()
	send(active, "/")
	time.Sleep(100 * time.Millisecond)
	queued, queuedReader := dial()
	send(queued, "/")
	time.Sleep(100 * time.Millisecond)
	process.Signal(syscall.SIGTERM)
	time.Sleep(100 * time.Millisecond)

	switch keepalive {
	case "keep-open":
		for i := 0; i < 2; i++ {
			send(idle, "/alivez")
			expect("idle", idleReader, false)
		}
	case "close-idle":
		expectEOF("idle", idleReader)
	case "close-after-response":
		send(idle, "/alivez")
		expect("idle", idleReader, true)
		expectEOF("idle", idleReader)
	}
	// The headers of the active request were sent before the signal.
	expect("active", activeReader, false)
	expect("queued", queuedReader, keepalive != "keep-open")
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("server exited: %v", err)
		}
	case <-time.After(time.Second):
		t.Error("server is still running")
	}
}
