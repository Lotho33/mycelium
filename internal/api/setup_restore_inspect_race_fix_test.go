package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mycelium/internal/backup"
	"mycelium/internal/core"
	"mycelium/internal/managers"
)

// setupRestoreInspect runs the gate (setupOpen) and then downloads and stages
// the backup: while it is inside that download another request can close the
// setup (POST /setup/save) or run the restore (POST /setup/restore/apply).
// These two tests hold an upload mid-flight to show what happens then.

// stalledUpload is a request body that stops on its first Read until the test
// releases it, keeping the handler inside the download of the backup.
type stalledUpload struct {
	r       *bytes.Reader
	started chan struct{}
	allowed chan struct{}
	once    sync.Once
}

func (u *stalledUpload) Read(p []byte) (int, error) {
	u.once.Do(func() {
		close(u.started)
		<-u.allowed
	})
	return u.r.Read(p)
}

// auditLANRequest is a request from the local network under a LAN Host name:
// the only kind the setup accepts.
func auditLANRequest(method, target string, body io.Reader, contentType string) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.Host = "192.168.1.10:8000"
	req.RemoteAddr = "192.168.1.20:40000"
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req
}

// auditBackupFile exports the configuration of a throwaway "old server" and
// returns the file together with the hash of its admin password.
func auditBackupFile(t *testing.T, password, serverHost string) (file []byte, hash string) {
	t.Helper()
	useFreshBase(t)
	hash, err := core.GetPasswordHash(password)
	if err != nil {
		t.Fatal(err)
	}
	if err := managers.Settings.SaveInternal(map[string]any{
		"master_admin_hash": hash,
		"server_host":       serverHost,
	}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := backup.Export(&buf, ""); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes(), hash
}

func auditUploadBody(t *testing.T, file []byte) (body, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("passphrase", ""); err != nil {
		t.Fatal(err)
	}
	fw, err := mw.CreateFormFile("file", "old"+backup.Ext)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(file); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), mw.FormDataContentType()
}

func auditSetupFormBody(t *testing.T, password string) (body, contentType string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("master_admin_password", password); err != nil {
		t.Fatal(err)
	}
	if err := mw.WriteField("master_admin_password_confirm", password); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), mw.FormDataContentType()
}

// TestSetupRestoreInspectRaceSetupClose: an upload still arriving must neither
// hold up the admin closing the setup nor be staged once the setup is closed.
func TestSetupRestoreInspectRaceSetupClose(t *testing.T) {
	oldBase := core.BasePath
	t.Cleanup(func() {
		core.BasePath = oldBase
		managers.Settings.Load()
	})
	file, _ := auditBackupFile(t, "old-server-password", "10.0.0.5")
	useFreshBase(t) // the new server: the setup is still open

	body, contentType := auditUploadBody(t, file)
	up := &stalledUpload{r: bytes.NewReader([]byte(body)), started: make(chan struct{}), allowed: make(chan struct{})}
	irec := httptest.NewRecorder()
	inspectDone := make(chan struct{})
	go func() {
		defer close(inspectDone)
		setupRestoreInspect(irec, auditLANRequest(http.MethodPost, "/setup/restore/inspect", up, contentType))
	}()
	<-up.started // the handler is inside the download

	formBody, formType := auditSetupFormBody(t, "new-server-password")
	srec := httptest.NewRecorder()
	saveDone := make(chan struct{})
	go func() {
		defer close(saveDone)
		saveSetup(srec, auditLANRequest(http.MethodPost, "/setup/save", strings.NewReader(formBody), formType))
	}()
	select {
	case <-saveDone:
	case <-time.After(20 * time.Second):
		close(up.allowed)
		t.Fatal("POST /setup/save is blocked by an upload that stopped arriving")
	}
	if srec.Code != http.StatusSeeOther {
		t.Fatalf("POST /setup/save: %d %s", srec.Code, srec.Body.String())
	}

	close(up.allowed)
	<-inspectDone
	if irec.Code != http.StatusForbidden {
		t.Fatalf("inspect finished after the setup closed: %d, want 403", irec.Code)
	}
	if h := backup.StagedAdminHash(); h != "" {
		t.Fatal("the backup was staged after the setup closed")
	}
}

// TestSetupRestoreInspectRaceApplyStagingSwap: reading the staged admin hash
// and scheduling the choice (setupRestoreApply) must see the same staging, so
// an inspect running at the same time can't swap the backup in between.
func TestSetupRestoreInspectRaceApplyStagingSwap(t *testing.T) {
	oldBase := core.BasePath
	t.Cleanup(func() {
		core.BasePath = oldBase
		managers.Settings.Load()
	})
	oldRestart := setupRestart
	setupRestart = func() {}
	t.Cleanup(func() { setupRestart = oldRestart })

	fileA, hashA := auditBackupFile(t, "old-server-password-a", "10.0.0.5")
	fileB, _ := auditBackupFile(t, "old-server-password-b", "10.0.0.9")
	useFreshBase(t)

	// Backup A is the one read so far.
	bodyA, typeA := auditUploadBody(t, fileA)
	recA := httptest.NewRecorder()
	setupRestoreInspect(recA, auditLANRequest(http.MethodPost, "/setup/restore/inspect", strings.NewReader(bodyA), typeA))
	if recA.Code != http.StatusOK {
		t.Fatalf("inspect A: %d %s", recA.Code, recA.Body.String())
	}

	// B arrives while the admin applies the restore.
	bodyB, typeB := auditUploadBody(t, fileB)
	up := &stalledUpload{r: bytes.NewReader([]byte(bodyB)), started: make(chan struct{}), allowed: make(chan struct{})}
	irec := httptest.NewRecorder()
	inspectDone := make(chan int, 1)
	go func() {
		setupRestoreInspect(irec, auditLANRequest(http.MethodPost, "/setup/restore/inspect", up, typeB))
		inspectDone <- irec.Code
	}()
	<-up.started

	arec := httptest.NewRecorder()
	applyDone := make(chan int, 1)
	go func() {
		setupRestoreApply(arec, auditLANRequest(http.MethodPost, "/setup/restore/apply",
			strings.NewReader(`{"selection":{"identity":["admin_password"]}}`), "application/json"))
		applyDone <- arec.Code
	}()

	// The apply does not wait for B, and works on A from start to end.
	select {
	case code := <-applyDone:
		if code != http.StatusOK {
			close(up.allowed)
			t.Fatalf("apply: %d %s", code, arec.Body.String())
		}
	case <-time.After(20 * time.Second):
		close(up.allowed)
		t.Fatal("the apply is blocked by an upload still arriving")
	}
	close(up.allowed)
	if code := <-inspectDone; code != http.StatusForbidden {
		t.Fatalf("inspect finished after the setup closed: %d, want 403", code)
	}
	if got := managers.Settings.MasterAdminHash(); got != hashA {
		t.Fatal("the setup did not write the admin hash of the backup that was applied")
	}
	backup.ApplyPending()
	managers.Settings.Load()
	if got := managers.Settings.MasterAdminHash(); got != hashA {
		t.Fatal("the admin password changed at boot: the restore applied another backup")
	}
}
