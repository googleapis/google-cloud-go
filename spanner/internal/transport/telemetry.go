// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package transport

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/credentials/alts"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

const (
	// ServerTimingHeaderKey is the gRPC response metadata key carrying W3C Server-Timing values.
	ServerTimingHeaderKey = "server-timing"

	gfeTimingMetric   = "gfet4t7"
	afeTimingMetric   = "afe"
	maxDurationMillis = float64(math.MaxInt64 / time.Millisecond)
)

// ServerTiming holds parsed GFE (gfet4t7) and AFE (afe) latency metrics from
// gRPC Server-Timing response metadata.
type ServerTiming struct {
	GFELatencyMs  float64
	AFELatencyMs  float64
	HasGFELatency bool
	HasAFELatency bool
}

// GFELatency returns the parsed GFE latency as a time.Duration, or 0 when absent.
func (s ServerTiming) GFELatency() time.Duration {
	if !s.HasGFELatency {
		return 0
	}
	return millisToDuration(s.GFELatencyMs)
}

// AFELatency returns the parsed AFE latency as a time.Duration, or 0 when absent.
func (s ServerTiming) AFELatency() time.Duration {
	if !s.HasAFELatency {
		return 0
	}
	return millisToDuration(s.AFELatencyMs)
}

func millisToDuration(ms float64) time.Duration {
	if ms <= 0 || math.IsNaN(ms) {
		return 0
	}
	if ms >= maxDurationMillis {
		return math.MaxInt64
	}
	return time.Duration(math.Round(ms * float64(time.Millisecond)))
}

// ParseServerTimingHeaders extracts GFE (gfet4t7) and AFE (afe) latencies in
// milliseconds from gRPC Server-Timing response metadata without allocating.
// It performs a single-pass, quote-aware scan of each header value per W3C
// Server-Timing syntax: parameter names are matched case-insensitively, quoted
// values are accepted, the first dur parameter within a metric entry wins, and
// across repeated metric entries or multiple header values the last valid
// occurrence wins.
func ParseServerTimingHeaders(md metadata.MD) ServerTiming {
	var st ServerTiming
	for _, raw := range md.Get(ServerTimingHeaderKey) {
		parseServerTimingValue(raw, &st)
	}
	return st
}

// splitQuotedSegment splits s at the first unquoted occurrence of sep,
// respecting double-quoted strings and backslash escapes inside quotes.
// When sep is absent, it returns (s, "").
func splitQuotedSegment(s string, sep byte) (seg, rest string) {
	inQuotes := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inQuotes {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inQuotes = false
			}
			continue
		}
		if ch == '"' {
			inQuotes = true
		} else if ch == sep {
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

func parseServerTimingValue(raw string, st *ServerTiming) {
	for rest := raw; rest != ""; {
		var entry string
		entry, rest = splitQuotedSegment(rest, ',')
		name, params := splitQuotedSegment(entry, ';')
		if params == "" {
			continue
		}
		switch strings.TrimSpace(name) {
		case gfeTimingMetric:
			if ms, ok := parseFirstDurationParam(params); ok {
				st.GFELatencyMs, st.HasGFELatency = ms, true
			}
		case afeTimingMetric:
			if ms, ok := parseFirstDurationParam(params); ok {
				st.AFELatencyMs, st.HasAFELatency = ms, true
			}
		}
	}
}

func parseFirstDurationParam(params string) (float64, bool) {
	for rest := params; rest != ""; {
		var param string
		param, rest = splitQuotedSegment(rest, ';')
		if pName, pVal, ok := strings.Cut(param, "="); ok && strings.EqualFold(strings.TrimSpace(pName), "dur") {
			val := strings.TrimSpace(pVal)
			if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
				val = val[1 : len(val)-1]
			}
			if !isDecimalDuration(val) {
				return 0, false
			}
			ms, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return 0, false
			}
			return ms, true
		}
	}
	return 0, false
}

func isDecimalDuration(s string) bool {
	hasDigit, dots := false, 0
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case ch >= '0' && ch <= '9':
			hasDigit = true
		case ch == '.' && dots == 0:
			dots++
		default:
			return false
		}
	}
	return hasDigit
}

// IsDirectPathUsed reports whether ctx carries a gRPC peer authenticated via ALTS
// (indicating a DirectPath connection).
func IsDirectPathUsed(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	peerInfo, ok := peer.FromContext(ctx)
	if !ok || peerInfo == nil || peerInfo.AuthInfo == nil {
		return false
	}
	_, isALTS := peerInfo.AuthInfo.(alts.AuthInfo)
	return isALTS
}
