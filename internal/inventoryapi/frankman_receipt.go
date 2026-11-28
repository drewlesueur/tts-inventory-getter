package inventoryapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/drewlesueur/tts-inventory-getter/internal/model"
)

// SignFrankmanInventory binds the complete row payload to its dealership,
// listing scope and reuse deadline. The inventory service key already
// authorizes this Getter to send inventory to TapToSign.
func SignFrankmanInventory(key, dealer, source string, items []model.InventoryItem, deadline time.Time) (string, error) {
	if key == "" || key == "replace-with-strong-key" || dealer == "" || source == "" ||
		len(items) == 0 || !time.Now().Before(deadline) {
		return "", fmt.Errorf("Frankman inventory is expired or cannot be verified")
	}
	rows, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	// Canonicalize object keys so browser JSON serialization can be round-tripped.
	var fields []map[string]json.RawMessage
	if err := json.Unmarshal(rows, &fields); err != nil {
		return "", err
	}
	rows, err = json.Marshal(fields)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct {
		Dealer string    `json:"dealer"`
		Source string    `json:"source"`
		Until  time.Time `json:"until"`
		Digest [32]byte  `json:"digest"`
	}{dealer, source, deadline, sha256.Sum256(rows)})
	if err != nil {
		return "", err
	}
	payload := "frankman-inventory-v1." + base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
