package p2p

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/stretchr/testify/require"
)

// Block 954407 as https://broadcast.bsvblockchain.tech/chaintracks serves it.
const (
	ctHeight = 954407
	ctRoot   = "2ceecd605cce07065c4e2996428effc79a643b6b89706d42b4bfb56f6cad496a"
)

func chaintracksServer(t *testing.T, h http.HandlerFunc) *Chaintracks {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return NewChaintracks(srv.URL+"/chaintracks/", srv.Client())
}

func headerHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case fmt.Sprintf("/chaintracks/v2/header/height/%d", ctHeight):
			_, _ = fmt.Fprintf(w, `{"merkleRoot":%q,"height":%d,"hash":"00"}`, ctRoot, ctHeight)
		case "/chaintracks/v2/height":
			_, _ = w.Write([]byte(`{"height":977952}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Header not found"}`))
		}
	}
}

func mustHash(t *testing.T, s string) *chainhash.Hash {
	t.Helper()
	h, err := chainhash.NewHashFromHex(s)
	require.NoError(t, err)
	return h
}

func TestChaintracks_ValidRoot(t *testing.T) {
	ct := chaintracksServer(t, headerHandler())
	ok, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, ctRoot), ctHeight)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestChaintracks_WrongRoot(t *testing.T) {
	ct := chaintracksServer(t, headerHandler())
	other := "00000000000000000000000000000000000000000000000000000000000000aa"
	ok, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, other), ctHeight)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestChaintracks_UnknownHeightIsInvalidNotError(t *testing.T) {
	ct := chaintracksServer(t, headerHandler())
	ok, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, ctRoot), 99999999)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestChaintracks_ServerErrorIsError(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		ct := chaintracksServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		ok, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, ctRoot), ctHeight)
		require.Error(t, err, "status %d", status)
		require.False(t, ok)
		_, err = ct.CurrentHeight(context.Background())
		require.Error(t, err, "status %d", status)
	}
}

func TestChaintracks_HeightMismatchIsError(t *testing.T) {
	ct := chaintracksServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"merkleRoot":%q,"height":1}`, ctRoot)
	})
	_, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, ctRoot), ctHeight)
	require.Error(t, err)
}

func TestChaintracks_BadBodyIsError(t *testing.T) {
	ct := chaintracksServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<html>`))
	})
	_, err := ct.IsValidRootForHeight(context.Background(), mustHash(t, ctRoot), ctHeight)
	require.Error(t, err)
	_, err = ct.CurrentHeight(context.Background())
	require.Error(t, err)
}

func TestChaintracks_CurrentHeight(t *testing.T) {
	ct := chaintracksServer(t, headerHandler())
	h, err := ct.CurrentHeight(context.Background())
	require.NoError(t, err)
	require.Equal(t, uint32(977952), h)
}

func TestChaintracks_CurrentHeightMissingIsError(t *testing.T) {
	ct := chaintracksServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	_, err := ct.CurrentHeight(context.Background())
	require.Error(t, err)
}

func TestChaintracks_TrackerDownIsNotInvalidProof(t *testing.T) {
	ct := chaintracksServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	err := NewSPV(ct).Verify(context.Background(), minedTx(t))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrInvalidProof)
}
