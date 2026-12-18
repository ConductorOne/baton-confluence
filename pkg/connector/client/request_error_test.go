package client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestVerifyErrorCodes(t *testing.T) {
	tests := []struct {
		name     string
		httpCode int
		want     codes.Code
	}{
		{"403 is PermissionDenied", http.StatusForbidden, codes.PermissionDenied},
		{"401 is Unauthenticated", http.StatusUnauthorized, codes.Unauthenticated},
		{"500 is Unavailable", http.StatusInternalServerError, codes.Unavailable},
		{"404 is NotFound", http.StatusNotFound, codes.NotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.httpCode)
				_, _ = w.Write([]byte("rejected"))
			}))
			defer srv.Close()

			ctx := context.Background()
			c, err := NewConfluenceClient(ctx, "user", "key", srv.URL)
			require.NoError(t, err)

			err = c.Verify(ctx)
			require.Error(t, err)

			wrapped := fmt.Errorf("outer: %w", fmt.Errorf("confluence-connector: failed to validate API keys: %w", err))
			st, _ := status.FromError(wrapped)
			require.Equal(t, tc.want, st.Code())
			require.Contains(t, wrapped.Error(), fmt.Sprintf("Status: %d", tc.httpCode))
			require.Contains(t, wrapped.Error(), "rejected")
		})
	}
}
