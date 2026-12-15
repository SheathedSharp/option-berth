package carriers

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

const trackingAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// TrackingGenerator creates human-readable tracking codes in the contract
// format TRK-XXXXXXXX. The last character is a mod-36 check digit over the
// payload so obviously mistyped codes can be rejected before a carrier lookup.
type TrackingGenerator struct {
	Length int
	Prefix string
}

// DefaultTrackingGenerator returns the Meridian format: TRK- plus 8 chars.
func DefaultTrackingGenerator() TrackingGenerator {
	return TrackingGenerator{Length: 8, Prefix: "TRK-"}
}

// Generate returns a crypto-random tracking code.
func (g TrackingGenerator) Generate() (string, error) {
	length := g.Length
	if length <= 1 {
		length = 8
	}
	prefix := g.Prefix
	if prefix == "" {
		prefix = "TRK-"
	}
	payloadLen := length - 1
	payload := make([]byte, payloadLen)
	for i := 0; i < payloadLen; i++ {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(trackingAlphabet))))
		if err != nil {
			return "", err
		}
		payload[i] = trackingAlphabet[idx.Int64()]
	}
	check := TrackingCheckChar(string(payload))
	return prefix + string(payload) + string(check), nil
}

// TrackingCheckChar computes the mod-len(alphabet) check character for a
// tracking payload using a position-weighted sum.
func TrackingCheckChar(payload string) byte {
	sum := 0
	for i := 0; i < len(payload); i++ {
		idx := strings.IndexByte(trackingAlphabet, payload[i])
		if idx < 0 {
			idx = 0
		}
		sum += (i + 1) * idx
	}
	return trackingAlphabet[sum%len(trackingAlphabet)]
}

// ValidateTrackingCode checks prefix, alphabet and check character.
func ValidateTrackingCode(code string) error {
	if code == "" {
		return errors.New("tracking code is empty")
	}
	upper := strings.ToUpper(code)
	if !strings.HasPrefix(upper, "TRK-") {
		return fmt.Errorf("tracking code %q lacks TRK- prefix", code)
	}
	body := strings.TrimPrefix(upper, "TRK-")
	if len(body) != 8 {
		return fmt.Errorf("tracking code %q must have 8 body characters", code)
	}
	for i := 0; i < len(body); i++ {
		if strings.IndexByte(trackingAlphabet, body[i]) < 0 {
			return fmt.Errorf("tracking code %q contains invalid character %q", code, body[i])
		}
	}
	if expected := TrackingCheckChar(body[:7]); body[7] != expected {
		return fmt.Errorf("tracking code %q failed checksum", code)
	}
	return nil
}

// LegacyRandomAlpha generates n characters from the tracking alphabet. It is
// kept separate from Generate so the dispatch path's historical TRK-<alpha>
// format remains compatible while the check-digit helper serves validation.
func LegacyRandomAlpha(n int) string {
	if n <= 0 {
		return ""
	}
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(trackingAlphabet))))
		if err != nil {
			out[i] = trackingAlphabet[0]
			continue
		}
		out[i] = trackingAlphabet[idx.Int64()]
	}
	return string(out)
}
