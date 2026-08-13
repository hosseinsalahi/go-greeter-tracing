// Copyright 2025 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
)

// otlpEndpoint returns the collector to export spans to, as host:port.
//
// The SDK would normally pick this up from OTEL_EXPORTER_OTLP_ENDPOINT, but
// OpenChoreo's "service" ClusterComponentType does not render workload
// environment variables into the Deployment at all — its container template
// takes only image, args and command from the workload, and sources env
// exclusively from dependencies and configurations. So nothing can inject the
// variable, the SDK falls back to localhost:4318, and every export fails with
// "connection refused".
//
// The env lookup is kept first so this stays overridable outside OpenChoreo;
// the default is what makes it work inside it.
func otlpEndpoint() string {
	if v := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); v != "" {
		return strings.TrimPrefix(strings.TrimPrefix(v, "http://"), "https://")
	}
	return "opentelemetry-collector.openchoreo-observability-plane.svc.cluster.local:4318"
}

func initTelemetry() (*sdktrace.TracerProvider, *sdkmetric.MeterProvider) {
	ctx := context.Background()

	// Create resource
	res, err := resource.Merge(
		resource.Default(),
		resource.NewWithAttributes(
			"", // Inherit SchemaURL from Default
			semconv.ServiceName("greeting-service"),
		),
	)
	if err != nil {
		log.Fatalf("failed to create resource: %v", err)
	}

	// Create OTLP HTTP Trace exporter
	traceExporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithInsecure(),
		otlptracehttp.WithEndpoint(otlpEndpoint()),
	)
	if err != nil {
		log.Fatalf("failed to create trace exporter: %v", err)
	}

	// Create tracer provider
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(traceExporter),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)

	// Without an explicit propagator the OTel Go SDK installs a no-op one, so
	// otelhttp.NewTransport injects no traceparent header and localization-service
	// starts a brand new trace. Both services then emit spans and neither ever
	// appears in the other's trace, which is invisible until you look for a
	// two-service trace and find only single-service ones.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	// Create Prometheus Metric exporter
	promExporter, err := prometheus.New()
	if err != nil {
		log.Fatalf("failed to create prometheus exporter: %v", err)
	}

	// Create meter provider
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(promExporter),
		sdkmetric.WithResource(res),
	)
	otel.SetMeterProvider(mp)

	return tp, mp
}

func main() {
	// Initialize telemetry (traces & metrics)
	tp, mp := initTelemetry()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(ctx); err != nil {
			log.Fatalf("Error shutting down tracer provider: %v", err)
		}
		if err := mp.Shutdown(ctx); err != nil {
			log.Fatalf("Error shutting down meter provider: %v", err)
		}
	}()

	serverMux := http.NewServeMux()

	// Wrap the handler with otelhttp to generate traces AND metrics for incoming requests
	handler := otelhttp.NewHandler(http.HandlerFunc(greet), "greeter-api")
	serverMux.Handle("/greeter/greet", handler)

	// Expose the Prometheus /metrics endpoint
	serverMux.Handle("/metrics", promhttp.Handler())

	serverPort := 9090
	server := http.Server{
		Addr:    fmt.Sprintf(":%d", serverPort),
		Handler: serverMux,
	}
	go func() {
		log.Printf("Starting HTTP Greeter on port %d\n", serverPort)
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP ListenAndServe error: %v", err)
		}
		log.Println("HTTP server stopped serving new requests.")
	}()

	stopCh := make(chan os.Signal, 1)
	signal.Notify(stopCh, syscall.SIGINT, syscall.SIGTERM)
	<-stopCh // Wait for shutdown signal

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	log.Println("Shutting down the server...")
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Fatalf("HTTP shutdown error: %v", err)
	}
	log.Println("Shutdown complete.")
}

func greet(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// Simulate some workload and latency, creating a child span
	tracer := otel.Tracer("greeting-service")
	ctx, span := tracer.Start(r.Context(), "processing-greeting")
	defer span.End()

	// Check for intentional latency spike override
	delayStr := r.URL.Query().Get("delay")
	var latency time.Duration
	if delayStr != "" {
		if d, err := time.ParseDuration(delayStr + "ms"); err == nil {
			latency = d
		}
	}

	// Default to random 100ms-500ms if no override provided
	if latency == 0 {
		latency = time.Duration(100+rand.Intn(400)) * time.Millisecond
	}

	// Simulate high CPU load (busy-wait)
	end := time.Now().Add(latency)
	for time.Now().Before(end) {
		select {
		case <-ctx.Done():
			return
		default:
			// Burn CPU cycles to create realistic load spike
		}
	}

	name := r.URL.Query().Get("name")
	if name == "" {
		name = "Stranger"
	}

	lang := r.URL.Query().Get("lang")
	if lang == "" {
		lang = "en"
	}

	greeting := "Hello"
	if lang != "en" {
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://localization-service:8080/translate?lang="+lang, nil)
		client := http.Client{Transport: otelhttp.NewTransport(http.DefaultTransport)}
		resp, err := client.Do(req)
		if err == nil {
			defer resp.Body.Close()
			buf := new(bytes.Buffer)
			buf.ReadFrom(resp.Body)
			greeting = buf.String()
		} else {
			log.Printf("ERROR calling downstream service: %v trace_id=%s",
				err, span.SpanContext().TraceID())
		}
	}

	fmt.Fprintf(w, "%s, %s!\n", greeting, name)

	// One line per request. Without this the service emits nothing but lifecycle
	// lines, so a component that has been up for a day has a handful of log
	// entries in total and the portal's Logs tab is empty for any recent time
	// window, which reads as a broken log pipeline rather than a quiet service.
	//
	// trace_id is the point of logging it here rather than in middleware: it ties
	// a line in the Logs tab to the span in the Traces tab for the same request.
	duration := time.Since(start)
	traceID := span.SpanContext().TraceID()
	log.Printf("INFO handled greet method=%s name=%q lang=%s delay=%s duration=%s trace_id=%s",
		r.Method, name, lang, latency.Round(time.Millisecond),
		duration.Round(time.Millisecond), traceID)

	// The alert this service carries says "requests are slow or failing", so make
	// the slow half of that visible in the logs and not only in the metric.
	if duration > time.Second {
		log.Printf("WARN slow greet request duration=%s threshold=1s trace_id=%s",
			duration.Round(time.Millisecond), traceID)
	}
}
