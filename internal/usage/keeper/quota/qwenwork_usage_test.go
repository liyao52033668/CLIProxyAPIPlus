package quota

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/usage/keeper/cpa/dto/apicall"
)

func TestQwenworkUsageFromRemaining(t *testing.T) {
	for _, tc := range []struct {
		body          string
		used, percent float64
		hasPercent    bool
	}{
		{`{"data":{"quota":{"total":200,"remaining":150}}}`, 50, 25, true},
		{`{"quota_total":0,"quota_remain":0}`, 0, 0, false},
		{`{"total":200,"remaining":200}`, 0, 0, true},
	} {
		p, err := parseQwenworkQuotaPayload(&apicall.Response{StatusCode: 200, Body: []byte(tc.body), BodyText: tc.body})
		if err != nil || p.Used == nil || *p.Used != tc.used || (p.UsedPercent != nil) != tc.hasPercent || tc.hasPercent && *p.UsedPercent != tc.percent {
			t.Fatalf("quota for %s = %+v, err=%v", tc.body, p, err)
		}
	}
}
