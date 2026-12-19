package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/pi-tavern/pi-tavern/internal/store"
)

func TestMemoriesAPIListScopedDeleteAndEphemeralGuard(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "webui_mem.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sess, err := st.CreateSession(ctx, "sess_mem_api", "card_mem_api", "记忆接口测试", "", `{}`)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	m1, err := st.AddMemoryWithSource(ctx, "card_mem_api", "promise", "雪夜归还钥匙", sess.ID, 3)
	if err != nil {
		t.Fatalf("AddMemoryWithSource: %v", err)
	}
	_, _ = st.AddMemoryWithSource(ctx, "other_card", "secret", "别的卡秘密", "other_sess", 1)

	srv := httptest.NewServer(NewHandlerWithOptions(st, Options{DataDir: t.TempDir()}))
	defer srv.Close()

	res, err := http.Get(srv.URL + "/api/memories?sessionId=" + sess.ID + "&query=钥匙")
	if err != nil {
		t.Fatalf("GET memories: %v", err)
	}
	defer res.Body.Close()
	var list struct {
		Memories  []store.MemoryItem `json:"memories"`
		Ephemeral bool               `json:"ephemeral"`
	}
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Memories) != 1 || list.Memories[0].ID != m1.ID || list.Ephemeral {
		t.Fatalf("unexpected memory list: %+v", list)
	}

	// Another card's memory id must not be deletable through this session.
	req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/memories?sessionId="+sess.ID+"&id=9999", nil)
	res2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE memory: %v", err)
	}
	defer res2.Body.Close()
	var del struct {
		OK      bool `json:"ok"`
		Deleted bool `json:"deleted"`
	}
	_ = json.NewDecoder(res2.Body).Decode(&del)
	if !del.OK || del.Deleted {
		t.Fatalf("cross-card delete should report deleted=false: %+v", del)
	}

	ephem, err := st.CreateEphemeralSession(ctx, "tmp_mem_api", store.ScratchCardID, store.ScratchActiveName, "无痕", "", `{}`, "")
	if err != nil {
		t.Fatalf("CreateEphemeralSession: %v", err)
	}
	res3, err := http.Get(srv.URL + "/api/memories?sessionId=" + ephem.ID)
	if err != nil {
		t.Fatalf("GET ephemeral memories: %v", err)
	}
	defer res3.Body.Close()
	var epList struct {
		Memories  []store.MemoryItem `json:"memories"`
		Ephemeral bool               `json:"ephemeral"`
	}
	_ = json.NewDecoder(res3.Body).Decode(&epList)
	if !epList.Ephemeral || len(epList.Memories) != 0 {
		t.Fatalf("ephemeral session should return empty isolated ledger: %+v", epList)
	}

	reqDel, _ := http.NewRequest(http.MethodDelete, srv.URL+"/api/memories?sessionId="+sess.ID+"&id="+jsonInt(m1.ID), nil)
	res4, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("DELETE own memory: %v", err)
	}
	defer res4.Body.Close()
	var del2 struct {
		OK      bool `json:"ok"`
		Deleted bool `json:"deleted"`
	}
	_ = json.NewDecoder(res4.Body).Decode(&del2)
	if !del2.OK || !del2.Deleted {
		t.Fatalf("owner delete failed: %+v", del2)
	}
	items, _ := st.SearchMemories(ctx, "card_mem_api", "", 10)
	if len(items) != 0 {
		t.Fatalf("memory not removed through API: %+v", items)
	}
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
