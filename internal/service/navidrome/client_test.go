package navidrome

import (
	"testing"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"go.uber.org/zap"
)

func TestAuthParamsUseConfiguredTokenPairOrPassword(t *testing.T) {
	cfg := config.NavidromeConfig{Password: "password", Token: "existing-token", Salt: "existing-salt"}
	params := NewClient(&cfg, zap.NewNop()).authParams()
	if params["t"] != cfg.Token || params["s"] != cfg.Salt {
		t.Fatal("configured token/salt must take precedence over a deployment password")
	}
	cfg.Token, cfg.Salt = "", ""
	params = NewClient(&cfg, zap.NewNop()).authParams()
	if params["s"] == "" || params["t"] != generateToken(cfg.Password, params["s"]) {
		t.Fatal("password authentication must generate a matching token/salt")
	}
}
