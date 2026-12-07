package sigclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"blite/internal/proto"
)

// ReportURL is the signal server's report endpoint for a signaling URL.
func ReportURL(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	u.Path, u.RawQuery, u.Fragment = "/v1/report", "", ""
	return u.String(), nil
}

// SendReport posts r to the signal server (POST /v1/report).
func SendReport(ctx context.Context, server string, r proto.Report) error {
	u, err := ReportURL(server)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(r)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("server: %s %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}
