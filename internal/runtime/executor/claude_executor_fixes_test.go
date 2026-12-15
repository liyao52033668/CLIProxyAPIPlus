package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/tidwall/gjson"
)

func TestNormalizeCacheControlScope(t *testing.T) {
	t.Run("preserves global blocks before any narrower breakpoint", func(t *testing.T) {
		in := []byte(`{"tools":[{"name":"t1","cache_control":{"type":"ephemeral","scope":"global"}}],"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`)
		out := normalizeCacheControlScope(in)
		if got := gjson.GetBytes(out, "tools.0.cache_control.scope").String(); got != "global" {
			t.Fatalf("tools.0 scope = %q, want global", got)
		}
		if got := gjson.GetBytes(out, "system.0.cache_control.scope").String(); got != "global" {
			t.Fatalf("system.0 scope = %q, want global", got)
		}
	})

	t.Run("drops global scope after an earlier unscoped breakpoint in evaluation order", func(t *testing.T) {
		in := []byte(`{"system":[{"type":"text","text":"cloaked","cache_control":{"type":"ephemeral"}},{"type":"text","text":"caller","cache_control":{"type":"ephemeral","scope":"global"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","scope":"global"}}]}]}`)
		out := normalizeCacheControlScope(in)
		if gjson.GetBytes(out, "system.1.cache_control.scope").Exists() {
			t.Fatalf("expected system.1 scope to be dropped: %s", out)
		}
		if got := gjson.GetBytes(out, "system.1.cache_control.type").String(); got != "ephemeral" {
			t.Fatalf("system.1 cache_control.type = %q, want ephemeral", got)
		}
		if gjson.GetBytes(out, "messages.0.content.0.cache_control.scope").Exists() {
			t.Fatalf("expected message scope to be dropped: %s", out)
		}
	})

	t.Run("unscoped tool breakpoint narrows later system global breakpoint", func(t *testing.T) {
		in := []byte(`{"tools":[{"name":"t1","cache_control":{"type":"ephemeral"}}],"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","scope":"global"}}]}`)
		out := normalizeCacheControlScope(in)
		if gjson.GetBytes(out, "system.0.cache_control.scope").Exists() {
			t.Fatalf("expected system.0 scope to be dropped after unscoped tool: %s", out)
		}
	})
}

func TestApplyCloakingSDKCLIEnsuresEmptyToolsArray(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	ginCtx, _ := gin.CreateTestContext(rec)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("User-Agent", "claude-cli/2.1.321 (external, sdk-cli)")
	ginCtx.Request = req
	ctx := context.WithValue(context.Background(), "gin", ginCtx)

	auth := &cliproxyauth.Auth{
		Provider: "claude",
		Attributes: map[string]string{
			"cloak_mode": "always",
		},
	}

	t.Run("injects empty tools array when omitted for sdk-cli", func(t *testing.T) {
		payload := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`)
		out, err := applyCloaking(ctx, &config.Config{}, auth, payload, "claude-sonnet-4-6", "sk-ant-api03-test")
		if err != nil {
			t.Fatalf("applyCloaking() error = %v", err)
		}
		tools := gjson.GetBytes(out, "tools")
		if !tools.Exists() || !tools.IsArray() || len(tools.Array()) != 0 {
			t.Fatalf("tools = %s, want []", tools.Raw)
		}
	})

	t.Run("preserves existing tools for sdk-cli", func(t *testing.T) {
		payload := []byte(`{"model":"claude-sonnet-4-6","tools":[{"name":"Read","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
		out, err := applyCloaking(ctx, &config.Config{}, auth, payload, "claude-sonnet-4-6", "sk-ant-api03-test")
		if err != nil {
			t.Fatalf("applyCloaking() error = %v", err)
		}
		if got := gjson.GetBytes(out, "tools.0.name").String(); got != "Read" {
			t.Fatalf("tools.0.name = %q, want Read", got)
		}
	})
}
