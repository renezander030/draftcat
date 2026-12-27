package gmail

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// readResponse bounds the complete body; callers interpret status and provider errors.
func readResponse(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return nil, fmt.Errorf("response read failed: %w", err)
	}
	if len(body) > 4<<20 {
		return nil, fmt.Errorf("response exceeds 4 MiB")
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

// providerExcerpt preserves useful diagnostics while removing known credentials
// and credential values returned anywhere in a JSON error body, before truncation.
func (g *GmailConnector) providerExcerpt(body []byte, limit int, extra ...string) string {
	secrets := append([]string{g.accessToken, g.token.Token, g.token.RefreshToken, g.token.ClientSecret}, extra...)
	var value any
	if json.Unmarshal(body, &value) == nil {
		var collect func(any)
		collect = func(value any) {
			switch v := value.(type) {
			case map[string]any:
				for key, child := range v {
					name := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
					switch name {
					case "token", "accesstoken", "refreshtoken", "clientsecret", "authorization":
						if secret, ok := child.(string); ok {
							secrets = append(secrets, secret)
						}
					}
					collect(child)
				}
			case []any:
				for _, child := range v {
					collect(child)
				}
			}
		}
		collect(value)
	}
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
	var replacements []string
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		encoded, _ := json.Marshal(secret)
		replacements = append(replacements, string(encoded[1:len(encoded)-1]), "[REDACTED]", secret, "[REDACTED]")
	}
	text := strings.NewReplacer(replacements...).Replace(string(body))
	return text[:min(limit, len(text))]
}
