package media_test

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/beginity/backend/internal/grant"
	"github.com/beginity/backend/internal/media/mediaclient"
	"github.com/google/uuid"
)

// Receipts, token-gated images and owner-only deletion: the three contracts
// the core API relies on to publish media without reading media tables.
func TestReceiptImagesAndDeletion(t *testing.T) {
	h := newHarness(t, "unshaped")
	h.startWorker()
	ctx := context.Background()
	alice, mallory := uuid.NewString(), uuid.NewString()
	src := videoFixture(t, "receipt.mp4", 640, 360, 5, 1200)
	st, _ := os.Stat(src)
	c := h.client(mediaclient.Options{})
	s, err := c.Create(ctx, h.uploadGrant(alice, "short", 1<<30), "short", "video/mp4", "r.mp4", st.Size())
	if err != nil {
		t.Fatal(err)
	}
	asset, err := c.Upload(ctx, s, src)
	if err != nil {
		t.Fatal(err)
	}
	// While processing there is no receipt (nothing unprocessed can be published).
	var status struct {
		Asset struct {
			Status, Receipt string
		} `json:"asset"`
	}
	getJSON(t, h.apiURL+"/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken, &status)
	if status.Asset.Status == "processing" && status.Asset.Receipt != "" {
		t.Fatal("receipt issued before processing finished")
	}
	if st, fc := h.waitAsset(asset, 2*time.Minute); st != "ready" {
		t.Fatalf("%s %s", st, fc)
	}
	getJSON(t, h.apiURL+"/v1/uploads/"+s.UploadID, "Upload "+s.SessionToken, &status)
	rc, err := h.receipt.Verify(status.Asset.Receipt)
	if err != nil || rc.Subject != alice || rc.AssetID != asset || rc.Kind != "short" || rc.Duration < 4500 {
		t.Fatalf("receipt %+v %v", rc, err)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	img := func(asset, variant, g string) int {
		res, err := noRedirect.Get(h.apiURL + "/v1/img/" + asset + "/" + variant + "?g=" + g)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := img(asset, "poster", h.playGrant(mallory, asset)); code != 302 {
		t.Fatalf("poster with grant: %d", code)
	}
	results := map[string]int{
		"poster without grant":          img(asset, "poster", ""),
		"poster with other asset grant": img(asset, "poster", h.playGrant(alice, uuid.NewString())),
		"poster with upload grant":      img(asset, "poster", h.uploadGrant(alice, "short", 1)),
		"unknown variant":               img(asset, "w9999", h.playGrant(alice, asset)),
	}
	for k, v := range results {
		if v != 404 {
			t.Errorf("%s: %d", k, v)
		}
	}
	// Deletion: only the owner's manage grant works; afterwards nothing is served.
	del := func(g string) int {
		req, _ := http.NewRequest("DELETE", h.apiURL+"/v1/assets/"+asset, nil)
		req.Header.Set("Authorization", "Bearer "+g)
		res, _ := http.DefaultClient.Do(req)
		res.Body.Close()
		return res.StatusCode
	}
	results["delete with mallory manage grant"] = del(h.manageGrant(mallory, asset))
	results["delete with play grant"] = del(h.playGrant(alice, asset))
	if results["delete with mallory manage grant"] != 404 || results["delete with play grant"] != 401 {
		t.Fatalf("unauthorized delete: %+v", results)
	}
	if code := del(h.manageGrant(alice, asset)); code != 204 {
		t.Fatalf("owner delete %d", code)
	}
	results["poster after delete"] = img(asset, "poster", h.playGrant(alice, asset))
	var pb struct{ Status string }
	getJSON(t, h.apiURL+"/v1/assets/"+asset+"/playback", "Bearer "+h.playGrant(alice, asset), &pb)
	if results["poster after delete"] != 404 || pb.Status == "ready" {
		t.Fatalf("deleted asset still served: %+v %s", results, pb.Status)
	}
	if _, exists, _ := h.store.Head(ctx, "img/"+asset+"/poster.jpg"); exists {
		t.Fatal("poster object survived deletion")
	}
	var srcKey string
	h.db.QueryRow(ctx, `SELECT source_key FROM media.assets WHERE id=$1`, asset).Scan(&srcKey)
	if _, exists, _ := h.store.Head(ctx, srcKey); exists {
		t.Fatal("source object survived deletion")
	}
	_ = grant.ScopeManage
	record(t, map[string]any{"receiptDurationMs": rc.Duration, "cases": results})
}
