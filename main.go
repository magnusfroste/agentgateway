// agentgateway: one OpenAI-compatible address for every agent in an
// AgentHotel, in front of the providers configured in the hotel's panel.
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "0.1.0"

func main() {
	env := envMap(os.Environ())
	token := strings.TrimSpace(env["GATEWAY_TOKEN"])
	if len(token) < 16 {
		fmt.Fprintln(os.Stderr, "GATEWAY_TOKEN is missing or shorter than 16 characters")
		os.Exit(1)
	}
	self := strings.ToLower(strings.TrimSpace(env["GATEWAY_SELF"]))
	if self == "" {
		self = "hotel"
	}
	var allow []string
	if s := strings.TrimSpace(env["GATEWAY_PROVIDERS"]); s != "" {
		allow = strings.Split(s, ",")
	}
	providers := loadProviders(env, self, allow)
	headerTimeout := 600 * time.Second
	if s, err := strconv.Atoi(env["GATEWAY_HEADER_TIMEOUT"]); err == nil && s > 0 {
		headerTimeout = time.Duration(s) * time.Second
	}
	maxBodyMB := int64(64)
	if s, err := strconv.ParseInt(env["GATEWAY_MAX_BODY_MB"], 10, 64); err == nil && s > 0 {
		maxBodyMB = s
	}
	dataDir := env["GATEWAY_DATA"]
	if dataDir == "" {
		dataDir = "/data"
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "data folder %s: %v; usage is logged to stdout only\n", dataDir, err)
		dataDir = ""
	}
	port := env["GATEWAY_PORT"]
	if port == "" {
		port = "8080"
	}
	g := &Gateway{
		providers:       providers,
		token:           token,
		defaultProvider: strings.ToLower(strings.TrimSpace(env["GATEWAY_DEFAULT_PROVIDER"])),
		streamUsage:     isTrue(env["GATEWAY_STREAM_USAGE"]),
		maxBody:         maxBodyMB << 20,
		client:          newClient(headerTimeout),
		usage:           &usageLog{dir: dataDir},
		callers:         newCallerCache(),
		now:             time.Now,
	}

	fmt.Printf("agentgateway %s on :%s, %d providers\n", version, port, len(providers))
	for _, slug := range sortedSlugs(providers) {
		host := providers[slug].BaseURL
		if u, err := url.Parse(host); err == nil {
			host = u.Host
		}
		fmt.Printf("  %s -> %s (%d models listed by the panel)\n", slug, host, len(providers[slug].Models))
	}
	if len(providers) == 0 {
		fmt.Println("  none: set INJECT_PROVIDER_ENV=true and redeploy, so the panel passes its providers")
	}

	srv := &http.Server{Addr: ":" + port, Handler: g, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	<-stop
	// Docker waits ten seconds before it kills: answers in flight get most of them.
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}

func isTrue(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
