// Copyright 2023 Google LLC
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

package storage

import (
	"os"
	"strconv"
	"time"

	"cloud.google.com/go/storage/experimental"
	storageinternal "cloud.google.com/go/storage/internal"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/api/option"
	"google.golang.org/api/option/internaloption"
)

const (
	dynamicReadReqIncreaseRateEnv   = "DYNAMIC_READ_REQ_INCREASE_RATE"
	dynamicReadReqInitialTimeoutEnv = "DYNAMIC_READ_REQ_INITIAL_TIMEOUT"
	// storageDisableHTTPMidStreamReadStallVar is a temporary, undocumented
	// internal rollback switch read once in NewClient and parsed with
	// strconv.ParseBool (defaulting to false when empty or unparseable). When
	// true, it disables mid-stream HTTP XML read stall detection along with
	// shared readerRetryState and known-length EOF handling. It does not affect
	// initial-response stall timeouts or gRPC reads, and is intended to be
	// removed after rollout soak.
	storageDisableHTTPMidStreamReadStallVar = "GOOGLE_CLOUD_GO_STORAGE_DISABLE_HTTP_MIDSTREAM_READ_STALL"
	defaultDynamicReadReqIncreaseRate       = 15.0
	defaultDynamicReqdReqMaxTimeout         = 1 * time.Hour
	// defaultDynamicReadBodyMaxTimeout caps the body abort threshold and falls
	// back to defaultDynamicReqdReqMaxTimeout when Min is at least
	// defaultDynamicReadBodyMaxTimeout / defaultStallTimeoutMultiplier.
	defaultDynamicReadBodyMaxTimeout = 20 * time.Minute
	defaultDynamicReadReqMinTimeout  = 500 * time.Millisecond
	defaultTargetPercentile          = 0.99
)

func init() {
	// initialize experimental options
	storageinternal.WithMetricExporter = withMetricExporter
	storageinternal.WithMetricInterval = withMetricInterval
	storageinternal.WithMeterProvider = withMeterProvider
	storageinternal.WithReadStallTimeout = withReadStallTimeout
	storageinternal.WithDirectConnectivityEnforced = withDirectConnectivityEnforced
	storageinternal.WithDirectPathXdsOverInterconnect = withDirectPathXdsOverInterconnect
	storageinternal.WithOtelMetrics = withOtelMetrics
	storageinternal.WithOtelDebugMetrics = withOtelDebugMetrics
	storageinternal.WithBufferPool = withBufferPool
	storageinternal.WithGRPCKeepalive = withGRPCKeepalive
}

// getDynamicReadReqIncreaseRateFromEnv returns the value set in the env variable.
// It returns defaultDynamicReadReqIncreaseRate if env is not set or the set value is invalid.
func getDynamicReadReqIncreaseRateFromEnv() float64 {
	increaseRate := os.Getenv(dynamicReadReqIncreaseRateEnv)
	if increaseRate == "" {
		return defaultDynamicReadReqIncreaseRate
	}

	val, err := strconv.ParseFloat(increaseRate, 64)
	if err != nil {
		return defaultDynamicReadReqIncreaseRate
	}
	return val
}

// getDynamicReadReqInitialTimeoutSecFromEnv returns the value set in the env variable.
// It returns the passed defaultVal if env is not set or the set value is invalid.
func getDynamicReadReqInitialTimeoutSecFromEnv(defaultVal time.Duration) time.Duration {
	initialTimeout := os.Getenv(dynamicReadReqInitialTimeoutEnv)
	if initialTimeout == "" {
		return defaultVal
	}

	val, err := time.ParseDuration(initialTimeout)
	if err != nil {
		return defaultVal
	}
	return val
}

// isHTTPMidStreamReadStallDisabled reports whether mid-stream HTTP XML read
// stall detection is disabled via storageDisableHTTPMidStreamReadStallVar.
func isHTTPMidStreamReadStallDisabled() bool {
	disabled, _ := strconv.ParseBool(os.Getenv(storageDisableHTTPMidStreamReadStallVar))
	return disabled
}

// set through storageClientOptions.
type storageConfig struct {
	useJSONforReads        bool
	readAPIWasSet          bool
	disableClientMetrics   bool
	enableOtelMetrics      bool
	enableOtelDebugMetrics bool
	metricExporter         *metric.Exporter
	metricInterval         time.Duration
	meterProvider          *metric.MeterProvider
	manualReader           *metric.ManualReader
	monitoringOpts         []option.ClientOption
	gcmExportOK            bool
	resourceOpts           []resource.Option // used by tests
	readStallTimeoutConfig *experimental.ReadStallTimeoutConfig
	grpcBidiReads          bool
	grpcAppendableUploads  bool
	grpcDirectPathEnforced bool
	bufferPool             experimental.BufferPool
	grpcKeepalive          *experimental.GRPCKeepaliveConfig
}

// newStorageConfig generates a new storageConfig with all the given
// storageClientOptions applied.
func newStorageConfig(opts ...option.ClientOption) storageConfig {
	var conf storageConfig
	for _, opt := range opts {
		if storageOpt, ok := opt.(storageClientOption); ok {
			storageOpt.ApplyStorageOpt(&conf)
		}
	}
	return conf
}

func (c *storageConfig) hasCustomMetricExporter() bool {
	return c.metricExporter != nil && *c.metricExporter != nil
}

// A storageClientOption is an option for a Google Storage client.
type storageClientOption interface {
	option.ClientOption
	ApplyStorageOpt(*storageConfig)
}

func withDirectConnectivityEnforced() option.ClientOption {
	return &withDirectPathEnforced{}
}

type withDirectPathEnforced struct {
	internaloption.EmbeddableAdapter
}

func (w *withDirectPathEnforced) ApplyStorageOpt(c *storageConfig) {
	c.grpcDirectPathEnforced = true
}

func withDirectPathXdsOverInterconnect() option.ClientOption {
	return internaloption.EnableDirectPathXdsOverInterconnect()
}

// WithJSONReads is an option that may be passed to [NewClient].
// It sets the client to use the Cloud Storage JSON API for object
// reads. Currently, the default API used for reads is XML, but JSON will
// become the default in a future release.
//
// Setting this option is required to use the GenerationNotMatch condition. We
// also recommend using JSON reads to ensure consistency with other client
// operations (all of which use JSON by default).
//
// Note that when this option is set, reads will return a zero date for
// [ReaderObjectAttrs].LastModified and may return different values for
// [ReaderObjectAttrs].CacheControl and [ReaderObjectAttrs].Etag.
func WithJSONReads() option.ClientOption {
	return &withReadAPI{useJSON: true}
}

// WithXMLReads is an option that may be passed to [NewClient].
// It sets the client to use the Cloud Storage XML API for object reads.
//
// This is the current default, but the default will switch to JSON in a future
// release.
func WithXMLReads() option.ClientOption {
	return &withReadAPI{useJSON: false}
}

type withReadAPI struct {
	internaloption.EmbeddableAdapter
	useJSON bool
}

func (w *withReadAPI) ApplyStorageOpt(c *storageConfig) {
	c.useJSONforReads = w.useJSON
	c.readAPIWasSet = true
}

type withDisabledClientMetrics struct {
	internaloption.EmbeddableAdapter
	disabledClientMetrics bool
}

// WithDisabledClientMetrics is an option that may be passed to [NewClient].
// gRPC metrics are enabled by default in the GCS client and will export the
// gRPC telemetry discussed in [gRFC/66] and [gRFC/78] to
// [Google Cloud Monitoring]. The option is used to disable metrics.
// Google Cloud Support can use this information to more quickly diagnose
// problems related to GCS and gRPC.
// Sending this data does not incur any billing charges, and requires minimal
// CPU (a single RPC every few minutes) or memory (a few KiB to batch the
// telemetry).
//
// The default is to enable client metrics. To opt-out of metrics collected use
// this option.
//
// [gRFC/66]: https://github.com/grpc/proposal/blob/master/A66-otel-stats.md
// [gRFC/78]: https://github.com/grpc/proposal/blob/master/A78-grpc-metrics-wrr-pf-xds.md
// [Google Cloud Monitoring]: https://cloud.google.com/monitoring/docs
func WithDisabledClientMetrics() option.ClientOption {
	return &withDisabledClientMetrics{disabledClientMetrics: true}
}

func (w *withDisabledClientMetrics) ApplyStorageOpt(c *storageConfig) {
	c.disableClientMetrics = w.disabledClientMetrics
}

type withMeterOptions struct {
	internaloption.EmbeddableAdapter
	// set sampling interval
	interval time.Duration
}

func withMetricInterval(interval time.Duration) option.ClientOption {
	return &withMeterOptions{interval: interval}
}

func (w *withMeterOptions) ApplyStorageOpt(c *storageConfig) {
	c.metricInterval = w.interval
}

type withMetricExporterConfig struct {
	internaloption.EmbeddableAdapter
	// exporter override
	metricExporter *metric.Exporter
}

func withMetricExporter(ex *metric.Exporter) option.ClientOption {
	return &withMetricExporterConfig{metricExporter: ex}
}

func (w *withMetricExporterConfig) ApplyStorageOpt(c *storageConfig) {
	c.metricExporter = w.metricExporter
}

type withTestMetricReaderConfig struct {
	internaloption.EmbeddableAdapter
	// reader override
	metricReader *metric.ManualReader
}

type withMeterProviderConfig struct {
	internaloption.EmbeddableAdapter
	// meter provider override
	meterProvider *metric.MeterProvider
}

func withMeterProvider(provider *metric.MeterProvider) option.ClientOption {
	return &withMeterProviderConfig{meterProvider: provider}
}

func (w *withMeterProviderConfig) ApplyStorageOpt(c *storageConfig) {
	c.meterProvider = w.meterProvider
}

func withTestMetricReader(ex *metric.ManualReader) option.ClientOption {
	return &withTestMetricReaderConfig{metricReader: ex}
}

func (w *withTestMetricReaderConfig) ApplyStorageOpt(c *storageConfig) {
	c.manualReader = w.metricReader
}

// withReadStallTimeout implements [experimental.WithReadStallTimeout].
func withReadStallTimeout(rstc *experimental.ReadStallTimeoutConfig) option.ClientOption {
	if rstc.Min == time.Duration(0) {
		rstc.Min = defaultDynamicReadReqMinTimeout
	}
	if rstc.TargetPercentile == 0 {
		rstc.TargetPercentile = defaultTargetPercentile
	}
	return &withReadStallTimeoutConfig{
		readStallTimeoutConfig: rstc,
	}
}

type withReadStallTimeoutConfig struct {
	internaloption.EmbeddableAdapter
	readStallTimeoutConfig *experimental.ReadStallTimeoutConfig
}

func (wrstc *withReadStallTimeoutConfig) ApplyStorageOpt(config *storageConfig) {
	config.readStallTimeoutConfig = wrstc.readStallTimeoutConfig
}

// WithGRPCBidiReads provides an [option.ClientOption] that may be passed to
// [NewGRPCClient].
//
// It instructs the client to use the bi-directional gRPC API for all standard object
// downloads. Additionally, this option is strictly required to use the
// [MultiRangeDownloader] surface.
//
// Note: This option is exclusively supported for gRPC clients.
func WithGRPCBidiReads() option.ClientOption {
	return &withGRPCBidiReadsConfig{}
}

type withGRPCBidiReadsConfig struct {
	internaloption.EmbeddableAdapter
}

func (w *withGRPCBidiReadsConfig) ApplyStorageOpt(config *storageConfig) {
	config.grpcBidiReads = true
}

// WithAppendableUploads provides an [option.ClientOption] that may be passed to
// [NewGRPCClient].
//
// It enables the client to use appendable object semantics for uploads by default.
//
// Note: This option is exclusively supported for gRPC clients.
func WithAppendableUploads() option.ClientOption {
	return &withGRPCAppendableUploadsConfig{}
}

type withGRPCAppendableUploadsConfig struct {
	internaloption.EmbeddableAdapter
}

func (w *withGRPCAppendableUploadsConfig) ApplyStorageOpt(config *storageConfig) {
	config.grpcAppendableUploads = true
}

// withGRPCKeepalive is the implementation of experimental.WithGRPCKeepalive.
func withGRPCKeepalive(cfg experimental.GRPCKeepaliveConfig) option.ClientOption {
	return &withGRPCKeepaliveConfig{cfg: cfg}
}

type withGRPCKeepaliveConfig struct {
	internaloption.EmbeddableAdapter
	cfg experimental.GRPCKeepaliveConfig
}

func (w *withGRPCKeepaliveConfig) ApplyStorageOpt(config *storageConfig) {
	config.grpcKeepalive = &w.cfg
}

func withOtelMetrics() option.ClientOption {
	return &withOtelMetricsConfig{}
}

type withOtelMetricsConfig struct {
	internaloption.EmbeddableAdapter
}

func (w *withOtelMetricsConfig) ApplyStorageOpt(c *storageConfig) {
	c.enableOtelMetrics = true
}

func withOtelDebugMetrics() option.ClientOption {
	return &withOtelDebugMetricsConfig{}
}

type withOtelDebugMetricsConfig struct {
	internaloption.EmbeddableAdapter
}

func (w *withOtelDebugMetricsConfig) ApplyStorageOpt(c *storageConfig) {
	c.enableOtelDebugMetrics = true
}

// withBufferPool sets the buffer pool used to allocate memory for parallel
// uploads. It backs [cloud.google.com/go/storage/experimental.WithBufferPool].
//
// This option is not supported at the moment.
func withBufferPool(pool experimental.BufferPool) option.ClientOption {
	return &withBufferPoolConfig{pool: pool}
}

type withBufferPoolConfig struct {
	internaloption.EmbeddableAdapter
	pool experimental.BufferPool
}

func (w *withBufferPoolConfig) ApplyStorageOpt(c *storageConfig) {
	c.bufferPool = w.pool
}
