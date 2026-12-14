package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// "\r" means "return to the beginning of the line" (without going to the
// next line), which means that each line will overwrite the previous one.
// (The HTML tags won't be visible in the terminal when querying with curl.)
const header = `<!DOCTYPE html>` + "\r" +
	`<html>` + "\r" +
	`<body style="background: %s; text-align: center;">` + "\r" +
	`<div style="padding: 4em;"></div>` + "\r" +
	`<span style="padding: 4em; background: %s;">` + "\r" +
	`<span style="padding: 2px; background: white;">` + "\r" +
	`%sThis is %s on %s/%s, serving %s for %s.` + "\n" +
	`</span>` + "\r" +
	`</span>` + "\r"

// The spaces erase the closing tags in the terminal.
const footer = `</body>` + "\r" +
	`</html>` + "\r" +
	`       ` + "\r"

// In the browser, draw each progress message on top of the previous one.
const progressStyle = `<style>p{background:white;margin:1em auto;width:9em;position:relative}` + "\r" +
	`p:not(:last-child){display:none}</style>` + "\r"

// curl only flushes its output to the terminal on \n, so each progress message
// ends with \n, and then we move the cursor back up. The escape sequence (and the
// padding that erases longer lines) are in an HTML comment to hide them from browsers.
const progressBegin = `<p>` + "\r" + `⏳ %[1]s<!--` + "\r" + `⏳ %-70[1]s` + "\n"
const progressEnd = "\x1b[A" + `-->`
const progressDone = `<p>` + "\r" + `⌛ %s` + "\n"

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
	w.Write([]byte(progressStyle))
	progress := func() string {
		return fmt.Sprintf("%.1f/%gs", time.Since(start).Seconds(), duration.Seconds())
	}
	for {
		fmt.Fprintf(w, progressBegin, progress())
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return false
		case <-done:
			fmt.Fprintf(w, progressEnd+progressDone, progress())
			return true
		case <-ticker.C:
			w.Write([]byte(progressEnd))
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

func serve(w http.ResponseWriter, r *http.Request) {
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

func main() {
	port := getEnv("PORT", "80")
	duration = getDuration("REQUEST_DURATION", "0")
	interval = getDuration("UPDATE_INTERVAL", "100ms")
	if interval == 0 {
		fatal("UPDATE_INTERVAL", "0", "a non-zero duration")
	}
	serving = getSlots("CONCURRENCY_LIMIT", "max", 1)
	queue = getSlots("QUEUE_LENGTH", "max", 0)
	fmt.Printf("Starting HTTP server (%s/%s) listening on port %s.\n", runtime.GOOS, runtime.GOARCH, port)
	http.HandleFunc("/", defaultHandler)
	http.HandleFunc("/alivez", alivez)
	http.HandleFunc("/readyz", readyz)
	http.HandleFunc("/status", status)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		fmt.Printf("Couldn't create server on port %s (%s).\n", port, err)
		fmt.Printf("You can change the port by setting the PORT environment variable.\n")
		os.Exit(1)
	}
}
