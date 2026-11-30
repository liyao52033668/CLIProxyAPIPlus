package antigravity

import (
	"errors"
	"fmt"
	"testing"
)

// TestResolveProjectID covers the login fallback: a missing project is an
// account property, while transport and decode failures must still surface.
func TestResolveProjectID(t *testing.T) {
	cases := []struct {
		name     string
		fetched  string
		err      error
		fallback string
		want     string
		wantErr  bool
	}{
		{
			name:    "discovered project is used",
			fetched: "my-project",
			want:    "my-project",
		},
		{
			name:     "discovered project wins over the fallback",
			fetched:  "my-project",
			fallback: "fallback-project",
			want:     "my-project",
		},
		{
			name:     "missing project uses the configured fallback",
			err:      fmt.Errorf("%w: no project_id in response", ErrProjectIDNotFound),
			fallback: "fallback-project",
			want:     "fallback-project",
		},
		{
			name:     "wrapped missing project uses the configured fallback",
			err:      fmt.Errorf("onboard: %w", fmt.Errorf("%w: no project_id", ErrProjectIDNotFound)),
			fallback: "  fallback-project  ",
			want:     "fallback-project",
		},
		{
			name:     "empty result without error uses the configured fallback",
			fallback: "fallback-project",
			want:     "fallback-project",
		},
		{
			name:    "missing project stays fatal without a fallback",
			err:     fmt.Errorf("%w: no project_id in response", ErrProjectIDNotFound),
			wantErr: true,
		},
		{
			name:    "empty result stays fatal without a fallback",
			wantErr: true,
		},
		{
			name:     "transport error is propagated even with a fallback",
			err:      errors.New("execute request: dial tcp: i/o timeout"),
			fallback: "fallback-project",
			wantErr:  true,
		},
		{
			name:     "unrelated error wins over a discovered project",
			fetched:  "my-project",
			err:      errors.New("decode response"),
			fallback: "fallback-project",
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveProjectID("user@example.com", tc.fetched, tc.err, tc.fallback)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got project %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("project = %q, want %q", got, tc.want)
			}
		})
	}
}
