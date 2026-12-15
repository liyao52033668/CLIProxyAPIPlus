package test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/cpa/dto/apicall"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/entities"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/quota"
)

func TestQwenworkProviderFetchesAccountContextAndWallets(t *testing.T) {
	acctBody := `{"data":{"plan":{"name":"Pro","is_personal_version":true,"next_refresh_date":"2026-06-01T00:00:00Z"},"quota":{"total":1000,"remaining":250}}}`
	walletsBody := `{"data":{"monthly_credits":{"total_balance":200},"longterm_credits":{"total_balance":30},"daily_credits":{"total_balance":20}}}`
	caller := &recordingManagementCaller{responses: []*apicall.Response{
		{StatusCode: 200, BodyText: acctBody, Body: json.RawMessage(acctBody)},
		{StatusCode: 200, BodyText: walletsBody, Body: json.RawMessage(walletsBody)},
	}}
	configs := quota.DefaultProviderConfigs()
	provider := quota.NewQwenworkProvider(caller, configs.Qwenwork)

	output, err := provider.Check(context.Background(), quota.ProviderInput{Identity: entities.UsageIdentity{Identity: "qwenwork-auth"}})
	if err != nil {
		t.Fatalf("Check returned error: %v", err)
	}
	if output.Provider != "qwenwork" {
		t.Fatalf("provider = %q, want qwenwork", output.Provider)
	}
	if len(caller.requests) != 2 {
		t.Fatalf("expected 2 api-call requests (account-context + wallets), got %d", len(caller.requests))
	}
	if caller.requests[0].URL != configs.Qwenwork.URL {
		t.Fatalf("first URL = %q, want %q", caller.requests[0].URL, configs.Qwenwork.URL)
	}
	if caller.requests[1].URL != configs.QwenworkWallets.URL {
		t.Fatalf("second URL = %q, want %q", caller.requests[1].URL, configs.QwenworkWallets.URL)
	}

	result, ok := output.Result.(quota.QwenworkResult)
	if !ok || result.Quota == nil {
		t.Fatalf("unexpected result: %#v", output.Result)
	}
	q := result.Quota
	if q.Plan != "Pro" || !q.IsPersonal || q.NextRefreshAt != "2026-06-01T00:00:00Z" {
		t.Fatalf("unexpected plan metadata: %+v", q)
	}
	assertFloatField(t, q.Total, 1000, "total")
	assertFloatField(t, q.Remaining, 250, "remaining")
	assertFloatField(t, q.Monthly, 200, "monthly")
	assertFloatField(t, q.Longterm, 30, "longterm")
	assertFloatField(t, q.Daily, 20, "daily")

	rows := quota.NormalizeQuotaRows(output)
	if len(rows) != 4 {
		t.Fatalf("expected 4 quota rows, got %#v", rows)
	}
	credits := findQuotaRow(t, rows, "credits")
	assertFloatField(t, credits.Limit, 1000, "credits limit")
	assertFloatField(t, credits.Remaining, 250, "credits remaining")
	assertFloatField(t, credits.Used, 750, "credits used")
	assertFloatField(t, credits.UsedPercent, 75, "credits usedPercent")
	if credits.ResetAt != "2026-06-01T00:00:00Z" {
		t.Fatalf("credits resetAt = %q, want 2026-06-01T00:00:00Z", credits.ResetAt)
	}
	assertFloatField(t, findQuotaRow(t, rows, "monthly_credits").Remaining, 200, "monthly_credits")
	assertFloatField(t, findQuotaRow(t, rows, "other_credits").Remaining, 30, "other_credits")
	assertFloatField(t, findQuotaRow(t, rows, "daily_credits").Remaining, 20, "daily_credits")
}

func TestQwenworkProviderParsesFlatPayloadAndToleratesWalletsFailure(t *testing.T) {
	flatBody := `{"plan_name":"Starter","is_personal":true,"quota_total":500,"quota_remain":100,"next_refresh_date":"2026-07-01T00:00:00Z"}`
	caller := &recordingManagementCaller{responses: []*apicall.Response{
		{StatusCode: 200, BodyText: flatBody, Body: json.RawMessage(flatBody)},
		{StatusCode: 500, BodyText: `{"error":"wallets unavailable"}`},
	}}
	provider := quota.NewQwenworkProvider(caller, quota.DefaultProviderConfigs().Qwenwork)

	output, err := provider.Check(context.Background(), quota.ProviderInput{Identity: entities.UsageIdentity{Identity: "qwenwork-flat"}})
	if err != nil {
		t.Fatalf("Check returned error: %v", err)
	}
	result := output.Result.(quota.QwenworkResult)
	if result.Quota.Plan != "Starter" || result.Quota.NextRefreshAt != "2026-07-01T00:00:00Z" {
		t.Fatalf("flat payload metadata lost: %+v", result.Quota)
	}
	rows := quota.NormalizeQuotaRows(output)
	if len(rows) != 1 {
		t.Fatalf("expected 1 quota row when wallets unavailable, got %d", len(rows))
	}
	credits := findQuotaRow(t, rows, "credits")
	assertFloatField(t, credits.Used, 400, "credits used")
	assertFloatField(t, credits.UsedPercent, 80, "credits usedPercent")
	if credits.ResetAt != "2026-07-01T00:00:00Z" {
		t.Fatalf("resetAt = %q, want 2026-07-01T00:00:00Z", credits.ResetAt)
	}
}

func TestQwenworkProviderReturnsAccountContextError(t *testing.T) {
	caller := &recordingManagementCaller{responses: []*apicall.Response{
		{StatusCode: 401, BodyText: `{"error":"unauthorized"}`, Body: json.RawMessage(`{"error":"unauthorized"}`)},
	}}
	provider := quota.NewQwenworkProvider(caller, quota.DefaultProviderConfigs().Qwenwork)

	_, err := provider.Check(context.Background(), quota.ProviderInput{Identity: entities.UsageIdentity{Identity: "qwenwork-err"}})
	if err == nil {
		t.Fatal("expected error for 401 response")
	}
	if !contains(err.Error(), "401") {
		t.Fatalf("expected status 401 in error, got %v", err)
	}
}
