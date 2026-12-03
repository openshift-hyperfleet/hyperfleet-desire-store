// Package telemetry configures the OpenTelemetry TracerProvider and text map
// propagators from standard OTEL_* environment variables.
package telemetry

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.37.0"
)

const (
	envOtelSDKDisabled             = "OTEL_SDK_DISABLED"
	envOtelTracesExporter          = "OTEL_TRACES_EXPORTER"
	envOtelExporterOtlpEndpoint    = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envOtelExporterOtlpTracesEndpt = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	envOtelExporterOtlpProtocol    = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envOtelExporterOtlpTracesProto = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	envOtelTracesSampler           = "OTEL_TRACES_SAMPLER"
	envOtelTracesSamplerArg        = "OTEL_TRACES_SAMPLER_ARG"
	defaultOtlpProtocol            = "grpc"
	protocolHTTPProtobuf           = "http/protobuf"
	defaultSamplingRate            = 1.0
	samplerAlwaysOn                = "always_on"
	samplerAlwaysOff               = "always_off"
	samplerTraceIDRatio            = "traceidratio"
	samplerParentBasedAlwaysOn     = "parentbased_always_on"
	samplerParentBasedAlwaysOff    = "parentbased_always_off"
	samplerParentBasedTraceIDRatio = "parentbased_traceidratio"
)

// InitTraceProvider initializes the global OpenTelemetry TracerProvider and
// TextMapPropagator from standard OTEL_* environment variables.
//
// When OTEL_SDK_DISABLED=true, it installs the configured propagator without a
// recording TracerProvider and returns (nil, nil). When no OTLP endpoint is
// configured (and OTEL_TRACES_EXPORTER is not "console"), the TracerProvider is
// created without an exporter so spans still generate trace_id and span_id for
// log and problem correlation.
func InitTraceProvider(
	ctx context.Context, serviceName, serviceVersion string,
) (*sdktrace.TracerProvider, error) {
	// Always install the configured propagator so traceparent extraction works
	// even when OTEL_SDK_DISABLED=true or resource/exporter setup fails.
	otel.SetTextMapPropagator(autoprop.NewTextMapPropagator())

	if strings.EqualFold(strings.TrimSpace(os.Getenv(envOtelSDKDisabled)), "true") {
		slog.InfoContext(ctx, "OpenTelemetry SDK disabled", "exporter", "none")
		return nil, nil
	}

	exporter, err := createExporter(ctx)
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}

	// Put service attributes before WithFromEnv so serviceName/serviceVersion
	// serve as defaults that OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override.
	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(serviceVersion),
		),
		resource.WithFromEnv(),
	)
	if err != nil {
		if exporter != nil {
			if shutdownErr := exporter.Shutdown(ctx); shutdownErr != nil {
				slog.WarnContext(ctx, "shutting down trace exporter after resource error", "error", shutdownErr)
			}
		}
		return nil, fmt.Errorf("create OpenTelemetry resource: %w", err)
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(selectSampler(ctx)),
	}
	if exporter != nil {
		opts = append(opts, sdktrace.WithBatcher(exporter))
	}

	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)

	return tp, nil
}

func createExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(envOtelTracesExporter))) {
	case "none":
		slog.InfoContext(ctx, "OpenTelemetry trace export disabled", "exporter", "none")
		return nil, nil
	case "console":
		exporter, err := stdouttrace.New(stdouttrace.WithWriter(os.Stdout))
		if err != nil {
			return nil, fmt.Errorf("create stdout trace exporter: %w", err)
		}
		slog.InfoContext(ctx, "OpenTelemetry trace exporter configured", "exporter", "console")
		return exporter, nil
	}

	endpoint := cmp.Or(
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpTracesEndpt)),
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpEndpoint)),
	)
	if endpoint == "" {
		slog.InfoContext(ctx, "OpenTelemetry OTLP endpoint not configured; spans will not be exported",
			"exporter", "none")
		return nil, nil
	}

	protocol := strings.ToLower(cmp.Or(
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpTracesProto)),
		strings.TrimSpace(os.Getenv(envOtelExporterOtlpProtocol)),
	))

	var (
		exporter sdktrace.SpanExporter
		err      error
	)
	switch protocol {
	case protocolHTTPProtobuf:
		exporter, err = otlptracehttp.New(ctx)
	case defaultOtlpProtocol, "":
		protocol = defaultOtlpProtocol
		exporter, err = otlptracegrpc.New(ctx)
	default:
		slog.WarnContext(ctx, "unrecognized OTLP protocol, falling back to grpc",
			"protocol", protocol, "default", defaultOtlpProtocol)
		protocol = defaultOtlpProtocol
		exporter, err = otlptracegrpc.New(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("create OTLP exporter (protocol=%s): %w", protocol, err)
	}

	slog.InfoContext(ctx, "OpenTelemetry trace exporter configured", "exporter", "otlp", "protocol", protocol)
	return exporter, nil
}

func selectSampler(ctx context.Context) sdktrace.Sampler {
	samplerType := strings.ToLower(strings.TrimSpace(os.Getenv(envOtelTracesSampler)))
	switch samplerType {
	case samplerAlwaysOn:
		return sdktrace.AlwaysSample()
	case samplerAlwaysOff:
		return sdktrace.NeverSample()
	case samplerTraceIDRatio:
		return sdktrace.TraceIDRatioBased(parseSamplingRate(ctx))
	case samplerParentBasedAlwaysOn, "":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case samplerParentBasedAlwaysOff:
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case samplerParentBasedTraceIDRatio:
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(parseSamplingRate(ctx)))
	default:
		slog.WarnContext(ctx, "unrecognized OpenTelemetry sampler, falling back to default",
			"sampler", samplerType, "default", samplerParentBasedAlwaysOn)
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
}

func parseSamplingRate(ctx context.Context) float64 {
	raw := strings.TrimSpace(os.Getenv(envOtelTracesSamplerArg))
	if raw == "" {
		return defaultSamplingRate
	}
	rate, err := strconv.ParseFloat(raw, 64)
	if err != nil || !(rate >= 0.0 && rate <= 1.0) {
		slog.WarnContext(ctx, "invalid OTEL_TRACES_SAMPLER_ARG value, falling back to default",
			"value", raw, "default", defaultSamplingRate)
		return defaultSamplingRate
	}
	return rate
}
