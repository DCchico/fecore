package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestSocialVersionFenceOrdersIncarnationNotContainerGeneration(t *testing.T) {
	vdag := "unit-social-fence"
	path := "/dev/shm/sn_" + vdag
	os.Remove(path)
	os.Remove(path + ".fence")
	os.Remove(path + ".lock")
	defer os.Remove(path)
	defer os.Remove(path + ".fence")
	defer os.Remove(path + ".lock")
	handler := NewStateProxyHandler()
	put := func(incarnation string, version int, body string, reset bool) StateResponse {
		payload, _ := json.Marshal(map[string]interface{}{
			"vdag_id": vdag, "op": "put", "incarnation": incarnation, "version": version, "reset": reset,
			"data": []byte(body),
		})
		rec := httptest.NewRecorder()
		handler.HandleSocialState(rec, httptest.NewRequest(http.MethodPost, "/social-state", bytes.NewReader(payload)))
		var response StateResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	if response := put("run-a", 2, `{"version":2,"members":[{"id":"2","ts":2}]}`, true); !response.Success {
		t.Fatalf("seed %+v", response)
	}
	older := put("run-b", 1, `{"version":1,"members":[{"id":"1","ts":1}]}`, false)
	if older.Success || older.Error == "" {
		t.Fatalf("foreign incarnation wrote %+v", older)
	}
	same := put("run-a", 3, `{"version":3,"members":[{"id":"3","ts":3}]}`, false)
	if !same.Success {
		t.Fatalf("newer version %+v", same)
	}
	conflict := put("run-a", 3, `{"version":3,"members":[{"id":"other","ts":9}]}`, false)
	if conflict.Success {
		t.Fatal("conflicting bytes replaced the visible version")
	}
	raw, err := os.ReadFile(path + ".fence")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"version":3`)) || bytes.Contains(raw, []byte(`"generation"`)) {
		t.Fatalf("fence %s", raw)
	}
}

func TestUnversionedSocialPutKeepsTheExistingCopyPath(t *testing.T) {
	vdag := "unit-social-unversioned"
	os.Remove("/dev/shm/sn_" + vdag)
	defer os.Remove("/dev/shm/sn_" + vdag)
	handler := NewStateProxyHandler()
	body, _ := json.Marshal(map[string]interface{}{"vdag_id": vdag, "op": "put", "data": []byte("[]")})
	rec := httptest.NewRecorder()
	handler.HandleSocialState(rec, httptest.NewRequest(http.MethodPost, "/social-state", bytes.NewReader(body)))
	var response StateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || !response.Success {
		t.Fatalf("put %+v %v", response, err)
	}
}
