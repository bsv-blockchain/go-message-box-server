package handlers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/bsv-blockchain/go-bsv-middleware/pkg/middleware"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/bsv-blockchain/go-message-box-server/internal/logger"
	"github.com/bsv-blockchain/go-message-box-server/pkg/livesocket"
	"github.com/bsv-blockchain/go-message-box-server/pkg/storage"
)

// feeRow holds fee information for a recipient (used by buildPerRecipientOutputs).
type feeRow struct {
	recipient    string
	recipientFee int
	allowed      bool
}

// OutputMappingError represents an error during output-to-recipient mapping.
type OutputMappingError struct {
	Code        string
	Description string
}

// Error returns error description from OutputMappingError.
func (e *OutputMappingError) Error() string {
	return e.Description
}

// Server holds shared dependencies for all handlers.
type Server struct {
	Store  storage.Store
	wallet sdk.Interface

	lookup  *LookupConfig
	handles storage.HandleStore // nil unless EnableLookup was called
	// p2p and destinations are nil unless EnableP2P was called.
	p2p          *P2PConfig
	destinations storage.P2PDestinationStore
	// verifySlots caps concurrent SPV verifications process-wide (EnableP2P).
	verifySlots chan struct{}
	// push is a test seam for the FCM push a stored paymail payment sends; nil
	// means firebase.SendFCMNotification.
	push func(ctx context.Context, recipient, messageID, messageBox string)
	// purchase and subs are nil unless EnablePurchases was called, and then
	// every handle the app does not generate for free needs a subscription.
	purchase *PurchaseConfig
	subs     storage.SubscriptionStore
	// now is a test seam; nil means time.Now. Handlers call it from whatever
	// goroutine serves the request, so it is set once before serving and never
	// reassigned, and what it closes over must be safe to read concurrently.
	now func() time.Time

	// listMessages bounds POST /listMessages pagination. It always holds a
	// valid value: NewServer seeds it with defaultListMessagesConfig, and
	// SetListMessagesConfig replaces it wholesale.
	listMessages ListMessagesConfig

	// maxBodyBytes caps a sent message body (MAX_MESSAGE_BODY_BYTES) on HTTP
	// and socket sends alike; -1 means no cap, as does 0, the zero value of a
	// Server not built by NewServer.
	maxBodyBytes int

	// live pushes stored messages to joined sockets; nil until
	// AttachWebSockets, and then never reassigned.
	live *livesocket.Registry

	// bus carries live pushes to the other instances that share the store;
	// nil unless live delivery is on and the store is a storage.LiveBus. Set
	// once in AttachWebSockets.
	bus storage.LiveBus

	// origin names this instance on the bus, so it skips its own events.
	origin string
}

// NewServer creates instance of Server used by all handlers.
func NewServer(store storage.Store, wallet sdk.Interface) *Server {
	return &Server{
		Store:        store,
		wallet:       wallet,
		listMessages: defaultListMessagesConfig(),
		maxBodyBytes: DefaultMaxMessageBodyBytes,
	}
}

// DefaultMaxMessageBodyBytes is the TS server's MAX_MESSAGE_BODY_BYTES default.
const DefaultMaxMessageBodyBytes = 1 << 20

// SetMaxMessageBodyBytes replaces the message body cap; -1 means no cap.
func (s *Server) SetMaxMessageBodyBytes(n int) { s.maxBodyBytes = n }

// SetListMessagesConfig replaces the POST /listMessages pagination bounds.
// Callers normally derive c from *config.Config once at startup; tests that
// want the TS-matching defaults can simply not call this at all.
func (s *Server) SetListMessagesConfig(c ListMessagesConfig) {
	s.listMessages = c
}

// timestampLayout labels times with a literal Z, so the value formatted must
// actually be UTC. Use formatTime rather than calling Format directly.
const timestampLayout = "2006-01-02T15:04:05.000Z"

// formatTime renders a timestamp for the wire. Backends store times in
// different zones — mongostore normalises to UTC, the SQL drivers round-trip
// the server's local offset — so the conversion happens here, once, and every
// backend reports the same instant.
func formatTime(t time.Time) string {
	return t.UTC().Format(timestampLayout)
}

// writeJSON writes a JSON response.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := encodeJSONNoEscape(w, v); err != nil {
		logger.Error("failed to write JSON response", "error", err)
	}
}

// encodeJSONNoEscape writes v as JSON to w without HTML-escaping '<', '>' and
// '&' the way encoding/json does by default. JS's JSON.stringify — which the
// TS reference server uses both to size its response-byte budget
// (listMessages.ts's appendMessage) and to write the actual response body —
// never escapes those characters, so every caller that must match TS's byte
// counts or wire bytes (readMessagePage's per-item accounting, and this
// function's own response body) needs this instead of json.Marshal/Encode.
func encodeJSONNoEscape(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// marshalJSONNoEscape is encodeJSONNoEscape for callers that need the encoded
// bytes rather than a stream, with the trailing newline json.Encoder.Encode
// appends removed so the byte count matches JSON.stringify's output exactly.
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := encodeJSONNoEscape(&buf, v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// writeError writes a JSON error response.
func writeError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, ErrorResponse{
		Status:      "error",
		Code:        code,
		Description: description,
	})
}

// getIdentityKey extracts the authenticated identity key from the request context.
// Returns empty string if not authenticated.
func getIdentityKey(r *http.Request) string {
	identity, err := middleware.ShouldGetAuthenticatedIdentity(r.Context())
	if err != nil {
		return ""
	}
	return identity.ToDERHex()
}

// isValidPubKey validates a public key hex string.
func isValidPubKey(key string) bool {
	_, err := ec.PublicKeyFromString(key)
	return err == nil
}

// toSDKInternalizeOutput converts a PaymentOutput to sdk.InternalizeOutput.
func toSDKInternalizeOutput(po PaymentOutput) (sdk.InternalizeOutput, error) {
	out := sdk.InternalizeOutput{
		OutputIndex: po.OutputIndex,
		Protocol:    sdk.InternalizeProtocol(po.Protocol),
	}

	if po.PaymentRemittance != nil {
		prefix, err := base64.StdEncoding.DecodeString(po.PaymentRemittance.DerivationPrefix)
		if err != nil {
			return out, fmt.Errorf("invalid derivationPrefix: %w", err)
		}

		suffix, err := base64.StdEncoding.DecodeString(po.PaymentRemittance.DerivationSuffix)
		if err != nil {
			return out, fmt.Errorf("invalid derivationSuffix: %w", err)
		}

		senderKey, err := ec.PublicKeyFromString(po.PaymentRemittance.SenderIdentityKey)
		if err != nil {
			return out, fmt.Errorf("invalid senderIdentityKey: %w", err)
		}

		out.PaymentRemittance = &sdk.Payment{
			DerivationPrefix:  prefix,
			DerivationSuffix:  suffix,
			SenderIdentityKey: senderKey,
		}
	}

	if po.InsertionRemittance != nil {
		out.InsertionRemittance = &sdk.BasketInsertion{
			Basket:             po.InsertionRemittance.Basket,
			CustomInstructions: string(po.InsertionRemittance.CustomInstructions),
			Tags:               po.InsertionRemittance.Tags,
		}
	}

	return out, nil
}

// buildPerRecipientOutputs maps payment outputs to recipients based on customInstructions or positional fallback.
func buildPerRecipientOutputs(outputs []PaymentOutput, deliveryFee int, feeRows []feeRow) (map[string][]PaymentOutput, error) {
	perRecipientOutputs := make(map[string][]PaymentOutput)
	// skip first output if it was for server delivery fee
	startIdx := 0
	if deliveryFee > 0 && len(outputs) > 0 {
		startIdx = 1
	}

	recipientSideOutputs := outputs[startIdx:]

	// Get recipients that require payment
	var feeRecipients []string
	for _, fr := range feeRows {
		if fr.recipientFee > 0 {
			feeRecipients = append(feeRecipients, fr.recipient)
		}
	}

	if len(feeRecipients) == 0 {
		return perRecipientOutputs, nil
	}

	// try explicit mapping via customInstructions.recipientIdentityKey
	outputsByRecipientKey := make(map[string][]PaymentOutput)
	usedIndexes := make(map[uint32]bool)

	for _, out := range recipientSideOutputs {
		recipientKey := extractRecipientKey(out)
		if recipientKey != "" {
			outputsByRecipientKey[recipientKey] = append(outputsByRecipientKey[recipientKey], out)
			usedIndexes[out.OutputIndex] = true
		}
	}

	if len(outputsByRecipientKey) == 0 {
		if len(recipientSideOutputs) < len(feeRecipients) {
			return nil, &OutputMappingError{
				Code:        "ERR_INSUFFICIENT_OUTPUTS",
				Description: fmt.Sprintf("Expected at least %d recipient output(s) but received %d", len(feeRecipients), len(recipientSideOutputs)),
			}
		}
		// positional fallback
		for i, r := range feeRecipients {
			if i < len(recipientSideOutputs) {
				perRecipientOutputs[r] = []PaymentOutput{recipientSideOutputs[i]}
			}
		}
	} else {
		// use tagged outputs
		for _, r := range feeRecipients {
			if tagged, ok := outputsByRecipientKey[r]; ok {
				perRecipientOutputs[r] = tagged
			}
		}

		// for any remaining fee recipients without tags, allocate unused outputs (positional)
		var unmapped []string
		for _, r := range feeRecipients {
			if _, ok := perRecipientOutputs[r]; !ok {
				unmapped = append(unmapped, r)
			}
		}

		if len(unmapped) > 0 {
			// filter to remaining (unused) outputs
			var remaining []PaymentOutput
			for _, out := range recipientSideOutputs {
				if !usedIndexes[out.OutputIndex] {
					remaining = append(remaining, out)
				}
			}

			if len(remaining) < len(unmapped) {
				return nil, &OutputMappingError{
					Code:        "ERR_INSUFFICIENT_OUTPUTS",
					Description: fmt.Sprintf("Expected at least %d additional recipient output(s) but only %d remain", len(unmapped), len(remaining)),
				}
			}

			for i, r := range unmapped {
				perRecipientOutputs[r] = []PaymentOutput{remaining[i]}
			}
		}
	}

	return perRecipientOutputs, nil
}

// extractRecipientKey extracts recipientIdentityKey from customInstructions.
func extractRecipientKey(out PaymentOutput) string {
	var raw json.RawMessage
	var instr struct {
		RecipientIdentityKey string `json:"recipientIdentityKey"`
	}

	if out.PaymentRemittance != nil && len(out.PaymentRemittance.CustomInstructions) > 0 {
		raw = out.PaymentRemittance.CustomInstructions
	} else if out.InsertionRemittance != nil && len(out.InsertionRemittance.CustomInstructions) > 0 {
		raw = out.InsertionRemittance.CustomInstructions
	}

	if len(raw) == 0 {
		return ""
	}
	if err := json.Unmarshal(raw, &instr); err != nil {
		return ""
	}
	return instr.RecipientIdentityKey
}
