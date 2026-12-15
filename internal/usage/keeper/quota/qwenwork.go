package quota

import (
	"context"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/cpa/dto/apicall"
)

type qwenworkProvider struct {
	caller        ManagementAPICaller
	config        APICallConfig
	walletsConfig APICallConfig
}

func NewQwenworkProvider(caller ManagementAPICaller, config APICallConfig, walletsConfig ...APICallConfig) ProviderHandler {
	var wallets APICallConfig
	if len(walletsConfig) > 0 && strings.TrimSpace(walletsConfig[0].URL) != "" {
		wallets = walletsConfig[0]
	} else {
		wallets = deriveQwenworkWalletsConfig(config)
	}
	return qwenworkProvider{caller: caller, config: config, walletsConfig: wallets}
}

func deriveQwenworkWalletsConfig(accountCfg APICallConfig) APICallConfig {
	fallback := DefaultProviderConfigs().QwenworkWallets
	walletsURL := fallback.URL
	if parsed, err := url.Parse(strings.TrimSpace(accountCfg.URL)); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parsed.Path = "/api/v1/adapter/user/wallets"
		parsed.RawQuery = ""
		parsed.Fragment = ""
		walletsURL = parsed.String()
	}
	headers := accountCfg.Headers
	if len(headers) == 0 {
		headers = fallback.Headers
	}
	return APICallConfig{
		Method:  "GET",
		URL:     walletsURL,
		Headers: headers,
	}
}

func (p qwenworkProvider) Check(ctx context.Context, input ProviderInput) (ProviderOutput, error) {
	response, err := p.caller.CallManagementAPI(ctx, apicall.Request{
		AuthIndex: input.Identity.Identity,
		Method:    p.config.Method,
		URL:       p.config.URL,
		Header:    p.config.Headers,
	})
	if err != nil {
		return ProviderOutput{}, err
	}
	usage, err := parseQwenworkQuotaPayload(response)
	if err != nil {
		return ProviderOutput{}, err
	}
	if strings.TrimSpace(p.walletsConfig.URL) != "" {
		walletsResp, errWallets := p.caller.CallManagementAPI(ctx, apicall.Request{
			AuthIndex: input.Identity.Identity,
			Method:    p.walletsConfig.Method,
			URL:       p.walletsConfig.URL,
			Header:    p.walletsConfig.Headers,
		})
		if errWallets == nil && walletsResp != nil {
			if monthly, longterm, daily, errParse := parseQwenworkWalletsPayload(walletsResp); errParse == nil {
				if monthly != nil {
					usage.Monthly = monthly
				}
				if longterm != nil {
					usage.Longterm = longterm
				}
				if daily != nil {
					usage.Daily = daily
				}
			}
		}
	}
	return ProviderOutput{Provider: "qwenwork", Result: QwenworkResult{Quota: usage}}, nil
}
