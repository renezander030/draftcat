package gmail

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// readResponse limits all provider replies before decoding or storing data.
func readResponse(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return nil, fmt.Errorf("response read failed: %w", err)
	}
	if len(body) > 4<<20 {
		return nil, fmt.Errorf("response exceeds 4 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func decodeObject(body []byte, target any) error {
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("Gmail response must be a JSON object")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("invalid Gmail response: %w", err)
	}
	return nil
}
