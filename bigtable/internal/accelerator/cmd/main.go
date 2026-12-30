// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Binary accelerator runs the in-process gRPC proxy daemon: it listens on a
// Unix domain socket, accepts standard google.bigtable.v2.Bigtable RPCs, and
// forwards each one through a Channel that rides the Jetstream
// session transport.
//
// One daemon serves one GCP project (and optionally a pinned instance /
// appProfile), or any project when --project is omitted. Cross-language
// clients spawn the binary, wait for the UDS to
// become connectable, then talk standard Bigtable V2 protos over it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/auth"
	"cloud.google.com/go/auth/credentials"
	"cloud.google.com/go/bigtable/internal/accelerator"
	metrics "cloud.google.com/go/bigtable/internal/metrics"
	"google.golang.org/api/option"
)

// identityResolveTimeout bounds the pre-bind identity resolution so a hung
// metadata server (GCE/GKE) can never stall daemon startup. On timeout the
// principal is left unresolved and the client falls back to its native path.
const identityResolveTimeout = 15 * time.Second

func main() {
	udsPath := flag.String("uds-path", "", "path to unix domain socket (required)")
	project := flag.String("project", "", "GCP project ID (optional; resolved per RPC when omitted)")
	instance := flag.String("instance", "", "Bigtable instance ID (optional, requires --project; resolved per RPC when omitted)")
	appProfile := flag.String("app-profile", "", "Bigtable app profile (optional; resolved per RPC when omitted)")
	// Fallback flag defaults to true so the daemon handles session_load < 1 and
	// falls back whenever session backend returns unimplemented.
	fallback := flag.Bool("fallback", true, "fall back to the classic bigtable.Client when session_load < 1 or whenever session backend returns unimplemented")
	// Endpoint overrides. When empty, NewChannel falls back to the
	// default Bigtable data-plane endpoint (bigtable.googleapis.com:443). The
	// spawning client supplies these when it targets a non-default endpoint or a
	// non-GDU universe.
	dataEndpoint := flag.String("data-endpoint", "", "override Bigtable data-plane endpoint, e.g. bigtable.googleapis.com:443 (optional)")
	universeDomain := flag.String("universe-domain", "", "override the service universe domain, e.g. googleapis.com (optional)")
	scopesFlag := flag.String("scopes", "", "comma-separated OAuth scopes to override the default data scope (optional)")
	quotaProject := flag.String("quota-project", "", "quota/billing project override (optional)")
	// User-agent prefix. Cross-language clients (e.g. the Python SDK) pass their
	// own client user agent here so the service sees both the caller and the
	// daemon build, e.g. "python-bigtable/2.1.0 go-acc/v1.38.0".
	userAgent := flag.String("user-agent", "", "user-agent prefix prepended to the daemon's own token (optional)")
	flag.Parse()

	if *udsPath == "" {
		log.Fatal("Missing required flag: --uds-path")
	}
	// Instance IDs are only unique within a project, so a pinned instance needs
	// a pinned project.
	if *project == "" && *instance != "" {
		log.Fatal("--instance requires --project")
	}

	// Only forward overrides that were actually set; leaving them unset lets
	// the default endpoint/universe-domain resolution apply.
	var opts []option.ClientOption
	if *dataEndpoint != "" {
		opts = append(opts, option.WithEndpoint(*dataEndpoint))
	}
	if *universeDomain != "" {
		opts = append(opts, option.WithUniverseDomain(*universeDomain))
	}
	// Caller opts are appended after the channel's defaults, so WithScopes here
	// overrides the hardcoded data scope.
	scopes := splitScopes(*scopesFlag)
	if len(scopes) > 0 {
		opts = append(opts, option.WithScopes(scopes...))
	}
	if *quotaProject != "" {
		opts = append(opts, option.WithQuotaProject(*quotaProject))
	}
	// Prepend the caller's user-agent prefix to the daemon's own token. Appended
	// after the channel's defaults so it overrides the default WithUserAgent; a
	// blank flag leaves the default (daemon-token-only) user agent untouched.
	if strings.TrimSpace(*userAgent) != "" {
		opts = append(opts, option.WithUserAgent(accelerator.ComposeUserAgent(*userAgent)))
	}

	ctx := context.Background()

	// Resolve ADC once, using the effective scopes the channel will dial with,
	// then hand the resolved credentials to both the channel (via
	// WithAuthCredentials) and the identity resolver below. This avoids a
	// second DetectDefault lookup in identity resolution and guarantees the
	// published principal matches the credentials the channel actually dials.
	effectiveScopes := scopes
	if len(effectiveScopes) == 0 {
		effectiveScopes = []string{accelerator.DataScope}
	}
	creds, err := resolveCredentials(ctx, credentials.DetectDefault, effectiveScopes)
	if err != nil {
		log.Fatal(err)
	}
	// Appended last so it overrides the channel's default credential resolution;
	// the dial can no longer re-resolve to a different principal than the one we
	// publish in identity.json.
	opts = append(opts, option.WithAuthCredentials(creds))

	// Pass the composed user agent as the CSM client_name so client-side
	// metrics are attributed to both the calling client library and the daemon
	// build, e.g. "python-bigtable/2.1.0 go-acc/v1.38.0". A blank --user-agent
	// yields the daemon token alone ("go-acc/v1.38.0").
	channel, err := accelerator.NewChannel(ctx, *project, *instance, *appProfile, accelerator.ComposeUserAgent(*userAgent), opts...)
	if err != nil {
		log.Fatalf("failed to construct accelerator channel: %v", err)
	}

	// Build the server with either a bare session channel or a FallbackChannel.
	// The FallbackChannel dials its own bigtable.Client (classic path) with the
	// same opts so both paths share credentials and endpoint.
	var srv *accelerator.Server
	if *fallback {
		fc, err := accelerator.NewFallbackChannel(ctx, channel, *project, *instance, *appProfile, opts...)
		if err != nil {
			log.Fatalf("failed to construct classic fallback channel: %v", err)
		}
		srv = accelerator.NewServer(*udsPath, fc)
	} else {
		srv = accelerator.NewServer(*udsPath, channel)
	}
	log.Printf("Starting accelerator daemon on UDS=%s project=%q instance=%q app-profile=%q data-endpoint=%q universe-domain=%q scopes=%q quota-project=%q user-agent=%q",
		*udsPath, *project, *instance, *appProfile, *dataEndpoint, *universeDomain, *scopesFlag, *quotaProject, accelerator.ComposeUserAgent(*userAgent))

	// Resolve and publish the daemon's identity BEFORE binding the socket, so
	// the file is present by the time the client detects a connectable UDS.
	// Non-fatal on failure: the client's verify step falls back to native. The
	// resolution is bound by a timeout so a hung metadata server can't stall
	// startup.
	identityCtx, cancelIdentity := context.WithTimeout(ctx, identityResolveTimeout)
	principal, credType, err := identityFromCreds(identityCtx, creds)
	if err != nil {
		log.Printf("warning: identity resolution failed: %v", err)
	}
	cancelIdentity()
	// Record effectiveScopes (not the raw override), so identity.json reflects
	// the scope the daemon actually dials with rather than an empty list when no
	// --scopes flag was passed.
	if err := writeIdentity(*udsPath, principal, credType, effectiveScopes); err != nil {
		log.Printf("warning: failed to write identity document: %v", err)
	}

	if err := srv.Start(); err != nil {
		log.Fatalf("failed to start accelerator server: %v", err)
	}
	defer srv.Stop()

	// Block until either the watchdog (stdin EOF or parent-PID change) trips or
	// the process receives a termination signal, then shut down cleanly.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	select {
	case <-srv.ShutdownChan():
		log.Printf("accelerator: watchdog-initiated shutdown, exiting...")
	case s := <-sigCh:
		log.Printf("accelerator: received %s, shutting down...", s)
	}
}

// resolveCredentials detects Application Default Credentials with the given
// scopes (using self-signed JWTs when applicable, matching EnableJwtWithScope)
// and verifies that they belong to the Google Default Universe. Fails closed if
// universe-domain resolution errors, times out, or returns a non-GDU domain.
func resolveCredentials(
	ctx context.Context,
	detect func(*credentials.DetectOptions) (*auth.Credentials, error),
	scopes []string,
) (*auth.Credentials, error) {
	creds, err := detect(&credentials.DetectOptions{
		Scopes:           scopes,
		UseSelfSignedJWT: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to resolve credentials: %w", err)
	}
	udCtx, cancel := context.WithTimeout(ctx, identityResolveTimeout)
	defer cancel()
	ud, err := creds.UniverseDomain(udCtx)
	if err != nil {
		return nil, fmt.Errorf("accelerator: failed to resolve credentials universe domain: %w", err)
	}
	if ud != metrics.DefaultUniverseDomain {
		return nil, fmt.Errorf("accelerator: not supported for non-default universe domain %q", ud)
	}
	return creds, nil
}

// splitScopes parses a comma-separated scopes flag into a trimmed, non-empty
// slice. Returns an empty (non-nil) slice when the flag is empty or blank, so
// callers get a consistent slice value and it marshals to [] rather than null.
func splitScopes(raw string) []string {
	scopes := []string{}
	for _, s := range strings.Split(raw, ",") {
		if s = strings.TrimSpace(s); s != "" {
			scopes = append(scopes, s)
		}
	}
	return scopes
}
