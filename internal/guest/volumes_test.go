package guest

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func TestVolumeCallTokenCheck(t *testing.T) {
	cases := []struct {
		name string
		auth string
		want bool
	}{
		{"missing", "", false},
		{"no bearer prefix", "token-of-the-job", false},
		{"empty bearer", "Bearer ", false},
		{"whitespace", "Bearer tok en", false},
		{"newline", "Bearer tok\nen", false},
		{"control", "Bearer tok\x00en", false},
		{"too long", "Bearer " + strings.Repeat("a", (16<<10)+1), false},
		{"simple token", "Bearer token-of-the-job", true},
		{"jwt-like", "Bearer eyJhbGci.eyJzdWIi.sig", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			req := httptest.NewRequest(http.MethodPost, "/_runherd/volumes/restore",
				bytes.NewBufferString(`{"workspace":"/opt/runherd/runner/_work/r/r","path":"node_modules","key":"k","version":"v"}`))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			_, err := volumeCall(req, func(_ context.Context, tok api.Secret, _ VolumeRequest) (RestoreResponse, error) {
				called = true
				if tok == "" {
					t.Error("expected non-empty token")
				}
				return RestoreResponse{Hit: true}, nil
			})
			if tc.want {
				if err != nil || !called {
					t.Fatalf("got called=%v err=%v, want success", called, err)
				}
				return
			}
			if called {
				t.Fatal("handler ran despite invalid bearer token")
			}
			if !httpjson.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("got err=%v, want %s", err, api.CodeUnauthorized)
			}
		})
	}
}

func TestVolumeCallRejectsMissingTokenBeforeBodyRead(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/_runherd/volumes/save", bytes.NewBufferString("{invalid-json"))
	_, err := volumeCall(req, func(context.Context, api.Secret, VolumeRequest) (SaveResponse, error) {
		t.Fatal("should not be called")
		return SaveResponse{}, nil
	})
	if !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("got err=%v, want %s", err, api.CodeUnauthorized)
	}
}

func TestVolumeCallRequiresFields(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/_runherd/volumes/restore", bytes.NewBufferString(`{"workspace":"/w","path":"","key":"k","version":"v"}`))
	req.Header.Set("Authorization", "Bearer valid-token")
	_, err := volumeCall(req, func(context.Context, api.Secret, VolumeRequest) (RestoreResponse, error) {
		t.Fatal("should not be called")
		return RestoreResponse{}, nil
	})
	if !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("got err=%v, want %s", err, api.CodeBadRequest)
	}
}
