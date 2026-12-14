package brokers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestProductModelCallbackReadsRotatingProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	t.Setenv("PRODUCT_MODEL_ACCESS_TOKEN_PATH", path)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := os.ReadFile(path)
		if err != nil || r.Header.Get("Authorization") != "Bearer "+string(token) {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"policies":{"u":{"resolvedPolicy":{"modelAccess":"catalog","spendWeekUsd":10,"spendWindowUsd":1,"houseFallback":true,"toolAccess":true},"contextTemplateKey":"default","contextFilePolicy":{"templateKey":"default","removedFiles":[]}}}}`)
	}))
	defer h.Close()
	t.Setenv("PRODUCT_MODEL_ACCESS_URL", h.URL)
	reader := ProductModelAccessFromEnv(nil)
	for _, v := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ReadRuntimePolicies(context.Background(), []string{"u"}); err != nil {
			t.Fatal(err)
		}
	}
}
