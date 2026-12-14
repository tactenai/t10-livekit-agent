package telemetry

import (
	"context"
	"fmt"

	kittelemetry "github.com/tactenai/t10-modkit/telemetry"
	"github.com/tactenai/t10-modkit/telemetry/signals"
)

// SetupOTel wires endpoint (an OTLP/HTTP URL, such as http://collector:4318)
// up as this process's real trace, metric and log pipeline, through
// t10-modkit's telemetry/signals: every StartTurn/StartStage span this package
// produces from here on is batched and exported, and every StartStage
// duration and count, and every turn outcome, is exported as a metric.
// serviceName identifies this process in the backend; use a different one
// per process (agent vs. client).
//
// Call the returned shutdown func before the process exits (it flushes
// anything still buffered). Skipping SetupOTel entirely is also fine: every
// telemetry.* call already degrades to a correctly-propagating no-op without
// it, so this is purely additive (see the package doc).
func SetupOTel(ctx context.Context, serviceName, endpoint string) (shutdown func(context.Context) error, err error) {
	if _, ok := kittelemetry.EndpointURL(endpoint); !ok {
		return nil, fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT must be a URL such as http://collector:4318, not %q", endpoint)
	}
	return signals.Setup(ctx, kittelemetry.Config{Name: serviceName, Endpoint: endpoint, HostResource: true},
		signals.Options{Metrics: true, Logs: true})
}
