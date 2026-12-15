package raccoon

import (
	"io"
	"strings"
	"testing"
)

func TestStreamObserverSeesRejectedFrameOnly(t *testing.T) {
	for _, late := range []bool{false, true} {
		for _, bad := range []struct{ frame, code string }{
			{`{"error":{"code":"user_model_rate_limited","message":"private-marker"},"usage":{"credit":0}}`, "model_rate_limited"},
			{`{"model":"wrong","choices":[{"delta":{"content":"private-marker"}}],"usage":{"credit":2}}`, "model_echo_mismatch"},
			{`{"choices":[{"delta":{"content":"private-marker"}}],"usage":{"credit":2}}`, "model_echo_missing"},
		} {
			prefix := ""
			want := 1
			if late {
				prefix = "data: " + `{"model":"demo","choices":[]}` + "\n\n"
				want++
			}
			var observed []string
			s, err := NewStreamWithObserver(strings.NewReader(prefix+"data: "+bad.frame+"\n\ndata: "+`{"model":"demo","usage":{"credit":99}}`+"\n\n"), "demo", func(payload []byte) {
				observed = append(observed, string(payload))
			})
			if late {
				if err != nil {
					t.Fatal(err)
				}
				raw, readErr := io.ReadAll(s)
				if readErr != nil || s.Failure == nil || s.Failure.Code != bad.code || strings.Contains(string(raw), "private-marker") {
					t.Fatalf("validation lost: %s %v", raw, readErr)
				}
			} else if err == nil || err.Error() != bad.code || s != nil {
				t.Fatalf("first-frame validation lost: %v", err)
			}
			if len(observed) != want || observed[len(observed)-1] != bad.frame {
				t.Fatalf("observer crossed terminal frame: %v", observed)
			}
		}
	}
}
