package diag

import (
	"context"
	"runtime"

	"blite/internal/proto"
	"blite/internal/redact"
	"blite/internal/sigclient"
)

// ReportURL is the signal server's report endpoint for a signaling URL.
func ReportURL(server string) (string, error) { return sigclient.ReportURL(server) }

// SendReport posts r to the signal server (POST /v1/report).
func SendReport(ctx context.Context, server string, r proto.Report) error {
	return sigclient.SendReport(ctx, server, r)
}

// maxSend is what the server takes in a report's log (its maxReport),
// with some room.
const maxSend = 500 << 10

// Send posts the report as one of kind "diag": the text and the JSON in its
// log, redacted like the app's logs, without a zip. base carries the version,
// build and OS.
func (r *Report) Send(ctx context.Context, server string, base proto.Report) error {
	rep := base
	if rep.Platform == "" {
		rep.Platform = runtime.GOOS
	}
	rep.Name, rep.Kind, rep.File = r.Host+" diag", "diag", "blite-diag"
	rep.Log = redact.Text(r.Full())
	if len(rep.Log) > maxSend { // the JSON repeats the text: keep the text
		rep.Log = redact.Text(r.Text)
		rep.Note = "JSON left out: too large"
	}
	if len(rep.Log) > maxSend {
		rep.Log = rep.Log[len(rep.Log)-maxSend:]
	}
	return SendReport(ctx, server, rep)
}
