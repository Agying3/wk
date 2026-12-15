package raccoonruntime

import (
	"encoding/json"
	"fmt"
	"testing"
	"workbuddy2api/internal/credentialstore"
	rc "workbuddy2api/internal/providers/raccoon"
)

func TestRaccoonBoundedRetiredHistory(t *testing.T) {
	var a storedAuthorization
	for i := 0; i < 3000; i++ {
		v, e := a.replace(rc.Credential{AccessToken: "test", RefreshToken: fmt.Sprint("synthetic-", i)})
		if e != nil {
			t.Fatal(e)
		}
		a = v
		if i%100 == 0 {
			raw, _ := json.Marshal(v)
			serialized, _ := json.Marshal(credentialstore.Record{Version: 1, Generation: uint64(i + 1), Payload: raw, AttemptID: "0123456789abcdef0123456789abcdef"})
			if len(serialized) > 64<<10 || len(a.Retired) > maxRetiredRefresh {
				t.Fatal("unbounded credential record", i, len(serialized))
			}
		}
	}
	if _, err := a.replace(rc.Credential{AccessToken: "new", RefreshToken: "synthetic-2998"}); err == nil {
		t.Fatal("recent token reused")
	}
	var legacy storedAuthorization
	for i := 0; i < 1400; i++ {
		legacy.Retired = append(legacy.Retired, tokenFingerprint(fmt.Sprint("old-", i)))
	}
	if _, err := legacy.replace(rc.Credential{RefreshToken: "old-0"}); err == nil {
		t.Fatal("lost legacy replay guard before validating candidate")
	}
	compact, e := legacy.replace(rc.Credential{RefreshToken: "different"})
	if e != nil || len(compact.Retired) > maxRetiredRefresh {
		t.Fatal("legacy history not compacted")
	}
}
