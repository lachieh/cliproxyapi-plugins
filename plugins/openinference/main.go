// Command openinference is a CLIProxyAPI native plugin that records every
// proxied LLM request as an OpenInference span and exports it over
// OTLP/HTTP. Build with -buildmode=c-shared; the C ABI lives in internal/cabi.
package main

import (
	"os"

	"go.opentelemetry.io/otel"

	"github.com/lachieh/cliproxyapi-plugins/internal/cabi"
)

var instance = newPlugin(cabi.Log, os.Getenv)

func init() {
	// The batch processor reports export errors here too; the exporter
	// already logs them once per outage.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		cabi.Log("debug", "openinference: otel", map[string]any{"error": err.Error()})
	}))
	cabi.Serve(cabi.Plugin{Handle: instance.handle, Shutdown: instance.shutdown})
}

func main() {}
