package server

import "testing"

func TestClassifyVideoOriginalRequest(t *testing.T) {
	cases := []struct {
		name      string
		values    map[string]string
		suffix    string
		wantOK    bool
		wantForce bool
		wantCont  string
		wantErr   bool
	}{
		{
			name:      "explicit static mp4",
			values:    map[string]string{"static": "true", "mediasourceid": "src-1"},
			suffix:    "mp4",
			wantOK:    true,
			wantForce: true,
			wantCont:  "mp4",
		},
		{
			name:      "unconstrained stream",
			values:    map[string]string{"mediasourceid": "src-1"},
			suffix:    "",
			wantOK:    true,
			wantForce: true,
			wantCont:  "",
		},
		{
			name:      "unconstrained stream with container",
			values:    map[string]string{},
			suffix:    "mp4",
			wantOK:    true,
			wantForce: false,
			wantCont:  "mp4",
		},
		{
			name:      "static false conversion",
			values:    map[string]string{"static": "false", "videocodec": "h264"},
			suffix:    "mp4",
			wantOK:    false,
			wantForce: false,
			wantCont:  "",
		},
		{
			name:      "explicit codec without static",
			values:    map[string]string{"videocodec": "h264"},
			suffix:    "mp4",
			wantOK:    false,
			wantForce: false,
			wantCont:  "",
		},
		{
			name:    "conflicting container query",
			values:  map[string]string{"static": "true", "container": "mkv"},
			suffix:  "mp4",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyVideoOriginalRequest(tc.values, tc.suffix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.eligible != tc.wantOK || got.forced != tc.wantForce || got.container != tc.wantCont {
				t.Fatalf("got %+v, want eligible=%t forced=%t container=%q", got, tc.wantOK, tc.wantForce, tc.wantCont)
			}
		})
	}
}
