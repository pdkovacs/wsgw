package internal

import (
	"context"
	"time"
	"wsgw/pkgs/monitoring"
	"wsgw/test/e2e/driver/internal/config"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type clientMonitoring struct {
	incMsgRecipientToReachCounter    func(ctx context.Context, count int64)
	incMsgCreatedCounter             func(ctx context.Context)
	incMsgParseErrCounter            func(ctx context.Context)
	incOutstandingMsgNotFoundCounter func(ctx context.Context)
	incdMsgTextMismatchCounter       func(ctx context.Context)
	recordDeliveryDurationMs         func(ctx context.Context, deliveryTime time.Duration)
	recordDeliveryDurationUs         func(ctx context.Context, deliveryTime time.Duration)
	recordDeliverySummary            func(ctx context.Context, summary deliverySummary)
}

func createMetrics(runId string) *clientMonitoring {
	incMsgRecipientToReachCounter := createCounter("ws.e2e.test.client.msg.recipient.counter", "MsgRecipientToReachCounter")
	incMsgCreatedCounter := createCounter("ws.e2e.test.client.msg.created", "MsgCreatedCounter")
	incMsgParseErrCounter := createCounter("ws.e2e.test.client.msg.parse.error", "MsgParseErrCounter")
	incMsgNotFoundCounter := createCounter("ws.e2e.test.client.outstanding.msg.notfound.error", "MsgNotFoundCounter")
	incdMsgTextMismatchCounter := createCounter("ws.e2e.test.client.outstanding.msg.text.mismatch.error", "dMsgTextMismatchCounter")

	deliveryDurationHistogramMs := monitoring.CreateHistogram(
		config.OtelScope,
		"ws.e2e.test.delivery.duration.ms",
		"Message delivery duration in milliseconds",
		"ms",
		metric.WithExplicitBucketBoundaries(0, 1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 2000, 4000, 8000, 16000),
	)
	deliveryDurationHistogramUs := monitoring.CreateHistogram(config.OtelScope, "ws.e2e.test.delivery.duration.us", "Message delivery duration in microseconds", "us")

	// Set once, when the run is over. The names already have the unit that Prometheus would append
	firstDelivery := createSecondsGauge("ws.e2e.test.run.first.delivery.timestamp.seconds", "When the run's first message arrived, in Unix time")
	lastDelivery := createSecondsGauge("ws.e2e.test.run.last.delivery.timestamp.seconds", "When the run's last message arrived, in Unix time")
	stalled := createSecondsGauge("ws.e2e.test.run.stalled.seconds", "How long no message arrived between the first and the last one: all gaps of 10 ms or more")

	attributes := metric.WithAttributes(attribute.KeyValue{Key: "runId", Value: attribute.StringValue(runId)})

	return &clientMonitoring{
		incMsgRecipientToReachCounter: func(ctx context.Context, count int64) {
			incMsgRecipientToReachCounter.Add(ctx, count, attributes)
		},
		incMsgCreatedCounter: func(ctx context.Context) {
			incMsgCreatedCounter.Add(ctx, 1, attributes)
		},
		incMsgParseErrCounter: func(ctx context.Context) {
			incMsgParseErrCounter.Add(ctx, 1, attributes)
		},
		incOutstandingMsgNotFoundCounter: func(ctx context.Context) {
			incMsgNotFoundCounter.Add(ctx, 1, attributes)
		},
		incdMsgTextMismatchCounter: func(ctx context.Context) {
			incdMsgTextMismatchCounter.Add(ctx, 1, attributes)
		},
		recordDeliveryDurationMs: func(ctx context.Context, deliveryDuration time.Duration) {
			deliveryDurationHistogramMs.Record(ctx, float64(deliveryDuration.Microseconds())/1000.0, attributes)
		},
		recordDeliveryDurationUs: func(ctx context.Context, deliveryDuration time.Duration) {
			deliveryDurationHistogramUs.Record(ctx, float64(deliveryDuration.Microseconds()), attributes)
		},
		recordDeliverySummary: func(ctx context.Context, summary deliverySummary) {
			firstDelivery.Record(ctx, unixSeconds(summary.first), attributes)
			lastDelivery.Record(ctx, unixSeconds(summary.last), attributes)
			stalled.Record(ctx, summary.stalled.Seconds(), attributes)
		},
	}
}

func unixSeconds(t time.Time) float64 {
	return float64(t.UnixMicro()) / 1e6
}

func createSecondsGauge(name string, desc string) metric.Float64Gauge {
	return monitoring.CreateFloat64Gauge(config.OtelScope, name, desc, "s")
}

func createCounter(name string, desc string) metric.Int64Counter {
	return monitoring.CreateCounter(config.OtelScope, name, desc)
}
