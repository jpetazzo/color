package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// We replace all the "\n" in the header with "\r".
// "\r" means "return to the beginning of the line" (without going to the
// next line), which means that each line will overwrite the previous one.
// The result is that all the styles, HTML tags, etc will be hidden when
// accessing the web server with curl.
// Note: make sure that the lines below aren't too wide. If they are wider
// than the terminal, it will go to the next line, and \r will erase the
// partial next line instead of the whole line.
var header = strings.ReplaceAll(`<!DOCTYPE html>
<html>
<style>
body {
  background: %s;
  text-align: center;
}
div { padding: 4em; }
span {
  background: %s;
  padding: 4em;
}
span span {
  background: white;
  padding: 2px;
}
/* Progress messages */
p {
  background: white;
  margin: 1em auto;
  width: 9em;
  position: relative;
}
/* Only show the last one */
p:not(:last-child) {
  display: none;
}
</style>
<body>
<div></div>
<span>
<span>
`, "\n", "\r") +
	`%sThis is %s on %s/%s, serving %s for %s.` + "\n" +
	`</span>` + "\r" +
	`</span>` + "\r"

// The spaces erase the closing tags in the terminal.
const footer = `</body>` + "\r" +
	`</html>` + "\r" +
	`       ` + "\r"

// By default, curl only flushes its output to the terminal on \n.
// So, each message ends with \n, and the following message moves
// the cursor back up, and overwrites the previous message.
// The cursor movement sequence is inside the <p> tag so that
// browsers don't show it.
//(Note: that's a bogus attribute, but it shouldn't be a problem.)
const progressFormat = `<p ` + "\r\x1b[A\x1b[J" + `>` + "\r" + `%s %.1f/%gs` + "\n"

var (
	duration time.Duration
	interval time.Duration
	// Requests being served
	serving chan struct{}
	// Requests being queued
	queue chan struct{}
	// Total number of requests completed, aborted, and rejected (for stats)
	completed int64
	aborted   int64
	rejected  int64
	// When true, send "Connection: close" with every response
	closeAfterResponse atomic.Bool
	// Effective configuration, shown in /status
	config = map[string]string{}
)

func getEnv(name string, value string) string {
	if env := os.Getenv(name); env != "" {
		value = env
	}
	config[name] = value
	return value
}

func getDuration(name string, value string) time.Duration {
	value = getEnv(name, value)
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		fatal(name, value, "a duration with a unit, e.g. 2.5s, 500ms")
	}
	return d
}

// getSlots makes a channel whose capacity is an integer, or "max". (A channel
// of empty structs doesn't allocate its buffer, so huge capacities are fine.)
func getSlots(name string, value string, min int) chan struct{} {
	value = getEnv(name, value)
	if value == "max" {
		return make(chan struct{}, math.MaxInt)
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < min {
		fatal(name, value, fmt.Sprintf("an integer >= %d, or max", min))
	}
	return make(chan struct{}, n)
}

func fatal(name string, value string, expected string) {
	fmt.Printf("Invalid value for %s: %q (expected %s).\n", name, value, expected)
	os.Exit(1)
}

// showProgress returns false if the client disconnected before the end.
func showProgress(w http.ResponseWriter, r *http.Request) bool {
	start := time.Now()
	done := time.After(duration)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// Each progress message erases the previous line.
	// Go to a new line so that we don't erase the first line.
	w.Write([]byte("\n"))
	progress := func(emoji string) {
		fmt.Fprintf(w, progressFormat, emoji, time.Since(start).Seconds(), duration.Seconds())
	}
	for {
		progress("⏳")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return false
		case <-done:
			progress("✅")
			return true
		case <-ticker.C:
		}
	}
}

func logRequest(r *http.Request, event string) {
	fmt.Printf("%s %s %s %s %s%s\n", r.RemoteAddr, r.Method, r.URL, r.Proto, r.Header["User-Agent"], event)
}

// The default request handler, which optionally implements slow requests,
// limited concurrency, queuing, and rejection when the queue is full.
func defaultHandler(w http.ResponseWriter, r *http.Request) {
	select {
	case serving <- struct{}{}:
	default:
		select {
		case queue <- struct{}{}:
		default:
			http.Error(w, "Too many concurrent requests.", http.StatusServiceUnavailable)
			atomic.AddInt64(&rejected, 1)
			logRequest(r, " rejected")
			return
		}
		logRequest(r, " queued")
		select {
		case serving <- struct{}{}:
			<-queue
		case <-r.Context().Done():
			<-queue
			atomic.AddInt64(&aborted, 1)
			logRequest(r, " aborted")
			return
		}
	}
	defer func() { <-serving }()
	serve(w, r)
}

func alivez(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintln(w, "ok")
}

func readyz(w http.ResponseWriter, r *http.Request) {
	if len(serving) == cap(serving) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	fmt.Fprintln(w, "ok")
}

func status(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.Encode(map[string]interface{}{
		"completed": atomic.LoadInt64(&completed),
		"aborted":   atomic.LoadInt64(&aborted),
		"rejected":  atomic.LoadInt64(&rejected),
		"serving":   len(serving),
		"queued":    len(queue),
		"config":    config,
	})
}

func getNamespace() string {
	if namespace := os.Getenv("NAMESPACE"); namespace != "" {
		return namespace
	}
	// If we're not running on Kubernetes, this will be empty.
	namespace, _ := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	return string(namespace)
}

var emojis = map[string]string{
	"red":     "🔴",
	"orange":  "🟠",
	"yellow":  "🟡",
	"green":   "🟢",
	"blue":    "🔵",
	"purple":  "🟣",
	"brown":   "🟤",
	"black":   "⚫",
	"white":   "⚪",
	"taco":    "🌮",
	"pizza":   "🍕",
	"burger":  "🍔",
	"rainbow": "🌈",
	"pasta":   "🍝",
	"sushi":   "🍣",
}

// If we're draining, tell the client that this connection is going down.
func setConnectionHeader(w http.ResponseWriter) {
	if closeAfterResponse.Load() {
		w.Header().Set("Connection", "close")
	}
}

func serve(w http.ResponseWriter, r *http.Request) {
	// Add the "connection: close" header if we received a signal
	// while the request was queued.
	setConnectionHeader(w)
	hostname := os.Getenv("HOSTNAME")
	namespace := getNamespace()
	displayName := hostname
	if namespace != "" {
		displayName = "pod " + namespace + "/" + hostname
	}
	podColor := strings.SplitN(hostname, "-", 2)[0]
	emoji := emojis[namespace] + emojis[podColor]
	fmt.Fprintf(w, header, namespace, podColor, emoji, displayName, runtime.GOOS, runtime.GOARCH, r.URL, r.RemoteAddr)
	event := ""
	if duration > 0 {
		logRequest(r, " serving")
		if !showProgress(w, r) {
			atomic.AddInt64(&aborted, 1)
			logRequest(r, " aborted")
			return
		}
		event = " completed"
	}
	w.Write([]byte(footer))
	atomic.AddInt64(&completed, 1)
	logRequest(r, event)
}

func handleSignals(behavior string, keepalive string, server *http.Server) {
	switch keepalive {
	case "keep-open", "close-idle", "close-after-response":
	default:
		fatal("DRAIN_KEEPALIVE_STRATEGY", keepalive, "keep-open, close-idle, or close-after-response")
	}
	switch behavior {
	case "exit":
		// Keep the default behavior of the go runtime,
		// aka immediately exit.
	case "ignore":
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
	case "drain":
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
		go drain(signals, keepalive, server)
	default:
		fatal("SIGNAL_BEHAVIOR", behavior, "exit, ignore, or drain")
	}
}

// When receiving a signal, wait until there are no active requests, then exit.
func drain(signals chan os.Signal, keepalive string, server *http.Server) {
	fmt.Printf("Received signal (%s), draining.\n", <-signals)
	switch keepalive {
	case "close-idle":
		// This closes idle connections right now, and
		// the other ones after their current response.
		server.SetKeepAlivesEnabled(false)
	case "close-after-response":
		closeAfterResponse.Store(true)
	}
	// Wait until there are no more requests (in queue or being served)
	for len(queue) > 0 || len(serving) > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	// Shutdown stops accepting new connections and waits
	// until all the responses have been completely sent.
	// (Note: we don't call Shutdown right away in this
	// function because it would stop listening to new
	// connections, and we want to allow that.)
	server.Shutdown(context.Background())
	fmt.Println("No active requests, exiting.")
	os.Exit(0)
}

func main() {
	port := getEnv("PORT", "80")
	duration = getDuration("REQUEST_DURATION", "0")
	interval = getDuration("UPDATE_INTERVAL", "100ms")
	if interval == 0 {
		fatal("UPDATE_INTERVAL", "0", "a non-zero duration")
	}
	serving = getSlots("CONCURRENCY_LIMIT", "max", 1)
	queue = getSlots("QUEUE_LENGTH", "max", 0)
	server := &http.Server{
		Addr: ":" + port,
		// Wrap the handler so that we automatically add the
		// "connection: close" header if/when we receive a
		// signal and need to terminate keepalive connections.
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			setConnectionHeader(w)
			http.DefaultServeMux.ServeHTTP(w, r)
		}),
	}
	handleSignals(getEnv("SIGNAL_BEHAVIOR", "exit"), getEnv("DRAIN_KEEPALIVE_STRATEGY", "keep-open"), server)
	fmt.Printf("Starting HTTP server (%s/%s) listening on port %s.\n", runtime.GOOS, runtime.GOARCH, port)
	http.HandleFunc("/", defaultHandler)
	http.HandleFunc("/alivez", alivez)
	http.HandleFunc("/readyz", readyz)
	http.HandleFunc("/status", status)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		fmt.Printf("Couldn't create server on port %s (%s).\n", port, err)
		fmt.Printf("You can change the port by setting the PORT environment variable.\n")
		os.Exit(1)
	}
	// If we reach that line, it means that the server is shutting down
	// (thanks to our signal handler). We need to make sure that the
	// server's goroutines keep running (to finish active requests)
	// so we call select {} here. Our drain() function will call Exit()
	// when all requests are done.
	select {}
}
