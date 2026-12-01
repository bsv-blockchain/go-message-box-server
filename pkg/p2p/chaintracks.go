package p2p

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// maxChaintracksBody bounds a Chaintracks response. A header or a height is
// a few hundred bytes.
const maxChaintracksBody = 64 << 10

// Chaintracks is a chaintracker.ChainTracker over the Chaintracks v2 HTTP API
// (GET /v2/header/height/{h} and GET /v2/height). It replaces WhatsOnChain for
// SPV, so a payment does not depend on a third-party rate limit.
//
// go-chaintracks has a client too, but it brings Teranode and its storage
// stack as dependencies, and its GetHeight drops errors. Two GET routes do
// not need that.
type Chaintracks struct {
	base   string // e.g. https://broadcast.bsvblockchain.tech/chaintracks, no trailing slash
	client *http.Client
}

var _ chaintracker.ChainTracker = (*Chaintracks)(nil)

// NewChaintracks returns a tracker for the Chaintracks server at baseURL, the
// path before /v2. A nil client gets one with a 15 second timeout.
func NewChaintracks(baseURL string, client *http.Client) *Chaintracks {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Chaintracks{base: strings.TrimRight(baseURL, "/"), client: client}
}

// IsValidRootForHeight reports whether root is the merkle root of the block
// at height. No block at that height is (false, nil), as in the WhatsOnChain
// tracker, so SPV answers ErrInvalidProof. Any other failure is an error, so
// the sender gets a 503 and retries.
func (c *Chaintracks) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	var header struct {
		MerkleRoot string `json:"merkleRoot"`
		Height     uint32 `json:"height"`
	}
	found, err := c.get(ctx, fmt.Sprintf("/v2/header/height/%d", height), &header)
	if err != nil || !found {
		return false, err
	}
	if header.Height != height {
		return false, fmt.Errorf("chaintracks header for height %d came back with height %d", height, header.Height)
	}
	got, err := chainhash.NewHashFromHex(header.MerkleRoot)
	if err != nil {
		return false, fmt.Errorf("chaintracks header %d: bad merkle root %q: %w", height, header.MerkleRoot, err)
	}
	return got.IsEqual(root), nil
}

// CurrentHeight returns the height of the best chain tip.
func (c *Chaintracks) CurrentHeight(ctx context.Context) (uint32, error) {
	var body struct {
		Height *uint32 `json:"height"`
	}
	found, err := c.get(ctx, "/v2/height", &body)
	if err != nil {
		return 0, err
	}
	if !found || body.Height == nil {
		return 0, fmt.Errorf("chaintracks height: no height in the response")
	}
	return *body.Height, nil
}

// get decodes a JSON response into out. A 404 is (false, nil).
func (c *Chaintracks) get(ctx context.Context, path string, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("chaintracks %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, maxChaintracksBody)
	switch {
	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, body)
		return false, nil
	case resp.StatusCode != http.StatusOK:
		_, _ = io.Copy(io.Discard, body)
		return false, fmt.Errorf("chaintracks %s: status %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return false, fmt.Errorf("chaintracks %s: %w", path, err)
	}
	return true, nil
}
