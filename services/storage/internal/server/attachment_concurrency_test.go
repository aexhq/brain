package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	core "github.com/aexhq/brain/services/brain/api"
	"github.com/aexhq/brain/services/storage/api"
	workspace "github.com/aexhq/brain/services/storage/client"
	"github.com/aexhq/brain/services/storage/internal/adapters/memory"
)

type attachmentBody struct {
	reader  io.Reader
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *attachmentBody) Read(out []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	return b.reader.Read(out)
}

type attachmentResult struct {
	item core.Attachment
	err  error
}

func blockedAttachment(t *testing.T, w *workspace.Workspace, ctx context.Context, id string) (<-chan attachmentResult, func()) {
	t.Helper()
	body := &attachmentBody{reader: strings.NewReader("attachment content"), started: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(body.release) })
	out := make(chan attachmentResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The first immutable chunk is stored before the next body read stalls.
		input := io.MultiReader(strings.NewReader(strings.Repeat("x", api.ChunkBytes)), body)
		item, err := w.UploadAttachment(ctx, id, "notes.txt", "text/plain", input)
		out <- attachmentResult{item, err}
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("attachment upload did not stop")
		}
	})
	select {
	case <-body.started:
	case result := <-out:
		t.Fatalf("upload failed before reading its body: %v", result.err)
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not reach its body")
	}
	return out, release
}

func attachmentOperation(t *testing.T, release func(), action func() error) {
	t.Helper()
	done := make(chan struct{})
	var err error
	go func() {
		defer close(done)
		err = action()
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("metadata operation did not stop")
		}
	})
	select {
	case <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled attachment body blocked session metadata")
	}
}

func TestStalledAttachmentDoesNotBlockMetadataOrLoseConcurrentState(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 15*time.Second)
	defer cancel()
	client, _ := service(t, memory.New(), memory.New())
	w := &workspace.Workspace{Client: client, Owner: "brain", Epoch: 1, MaxBytes: 16 << 20}
	first := core.Session{Tenant: "tenant", ID: "upload", Status: "idle"}
	slot := func(s core.Session) uint32 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(core.SessionKey(s.Tenant, s.ID)))
		return h.Sum32() % 64
	}
	other := core.Session{Tenant: "other", Status: "idle"}
	for n := range 4096 {
		other.ID = fmt.Sprintf("independent-%04d", n)
		if slot(first) == slot(other) {
			break
		}
	}
	if slot(first) != slot(other) {
		t.Fatal("fixture did not find a shared metadata-lock shard")
	}
	for _, s := range []core.Session{first, other} {
		if err := w.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	upload, release := blockedAttachment(t, w, ctx, first.ID)
	for _, s := range []*core.Session{&first, &other} {
		s.Status = "closed"
		attachmentOperation(t, release, func() error { return w.Save(ctx, *s) })
	}
	log, err := w.OpenLog(ctx, first, w.MaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	event, err := core.NewEvent("user.message", "", core.Input{Type: "user.message", Text: "retained during upload"})
	if err != nil {
		t.Fatal(err)
	}
	attachmentOperation(t, release, func() error {
		event, err = log.Append(event)
		return err
	})
	release()
	result := <-upload
	if result.err != nil {
		t.Fatal(result.err)
	}
	if _, err := w.Attachment(ctx, first.ID, result.item.Reference); err != nil {
		t.Fatal(err)
	}
	for _, s := range []core.Session{first, other} {
		got, err := w.Get(core.WithTenant(ctx, s.Tenant), s.ID)
		if err != nil || got.Status != "closed" {
			t.Fatalf("attachment finalization replaced concurrent metadata: %+v %v", got, err)
		}
	}
	events, _, err := w.ReadEvents(ctx, first.ID, "", 10, false)
	if err != nil || len(events) != 1 || events[0].ID != event.ID {
		t.Fatalf("attachment finalization replaced the concurrent transcript: %+v %v", events, err)
	}
}

func TestDeletionCompletesWhileAttachmentBodyIsStalled(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 15*time.Second)
	defer cancel()
	client, records := service(t, memory.New(), memory.New())
	w := &workspace.Workspace{Client: client, Owner: "brain", Epoch: 1, MaxBytes: 16 << 20}
	session := core.Session{Tenant: "tenant", ID: "deleting-upload", Status: "idle"}
	if err := w.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	upload, release := blockedAttachment(t, w, ctx, session.ID)
	identity := api.Identity{Tenant: session.Tenant, Session: session.ID, Owner: w.Owner, Epoch: w.Epoch}
	data := bytes.Repeat([]byte("x"), api.ChunkBytes)
	encoded, err := json.Marshal(api.Object{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	// Compute the chunk key without creating another object in the fixture.
	partial := fmt.Sprintf("%x", sha256.Sum256(encoded))
	object, err := client.GetObject(ctx, identity, partial)
	if err != nil || !bytes.Equal(object.Data, data) {
		t.Fatalf("upload had not stored its partial chunk: %v", err)
	}
	attachmentOperation(t, release, func() error {
		if err := w.Delete(ctx, session); err != nil {
			return err
		}
		return records.Erase(ctx, identity)
	})
	release()
	if result := <-upload; core.ErrorCode(result.err) != core.NotFound {
		t.Fatalf("late upload was finalized after deletion: %+v", result)
	}
	record, err := records.Get(ctx, identity)
	if err != nil || !record.Deleted || record.Attachments != "" {
		t.Fatalf("late upload changed the tombstone: %+v %v", record, err)
	}
	if _, err := client.GetObject(ctx, identity, partial); core.ErrorCode(err) != core.NotFound {
		t.Fatalf("erased partial upload remained readable: %v", err)
	}
}

func TestAttachmentFinalizationRechecksCapacityAfterStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 15*time.Second)
	defer cancel()
	client, records := service(t, memory.New(), memory.New())
	w := &workspace.Workspace{Client: client, Owner: "brain", Epoch: 1, MaxBytes: 16 << 20}
	session := core.Session{Tenant: "tenant", ID: "capacity", Status: "idle"}
	if err := w.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	identity := api.Identity{Tenant: session.Tenant, Session: session.ID, Owner: w.Owner, Epoch: w.Epoch}
	ref, size, err := client.Upload(ctx, identity, strings.NewReader("retained content"), 100)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]core.Attachment, 127)
	for n := range items {
		items[n] = core.Attachment{Reference: ref, Name: fmt.Sprintf("retained-%d.txt", n), MediaType: "text/plain", Size: size}
	}
	data, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	record, err := records.Get(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	record.Attachments, err = client.PutObject(ctx, identity, api.Object{Data: data, References: []string{ref}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := records.Put(ctx, identity, record, record.Revision); err != nil {
		t.Fatal(err)
	}
	upload, release := blockedAttachment(t, w, ctx, session.ID)
	other := &workspace.Workspace{Client: client, Owner: w.Owner, Epoch: w.Epoch, MaxBytes: w.MaxBytes}
	winner, err := other.UploadAttachment(ctx, session.ID, "last.txt", "text/plain", strings.NewReader("last attachment"))
	if err != nil {
		t.Fatal(err)
	}
	release()
	if result := <-upload; core.ErrorCode(result.err) != core.Overloaded {
		t.Fatalf("late upload did not recheck the attachment limit: %+v", result)
	}
	if _, err := w.Attachment(ctx, session.ID, winner.Reference); err != nil {
		t.Fatal(err)
	}
	record, err = records.Get(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	object, err := client.GetObject(ctx, identity, record.Attachments)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(object.Data, &items); err != nil || len(items) != 128 {
		t.Fatalf("attachment capacity changed: %d %v", len(items), err)
	}
}

func TestAttachmentFinalizationRejectsAFencedUploader(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 15*time.Second)
	defer cancel()
	client, records := service(t, memory.New(), memory.New())
	w := &workspace.Workspace{Client: client, Owner: "old", Epoch: 1, MaxBytes: 16 << 20}
	session := core.Session{Tenant: "tenant", ID: "fenced-upload", Status: "idle"}
	if err := w.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	upload, release := blockedAttachment(t, w, ctx, session.ID)
	identity := api.Identity{Tenant: session.Tenant, Session: session.ID, Owner: "new", Epoch: 2}
	if _, err := records.Claim(ctx, identity); err != nil {
		t.Fatal(err)
	}
	release()
	if result := <-upload; core.ErrorCode(result.err) != core.Conflict {
		t.Fatalf("fenced upload was finalized: %+v", result)
	}
	record, err := records.Get(ctx, identity)
	if err != nil || record.Owner != "new" || record.Epoch != 2 || record.Attachments != "" {
		t.Fatalf("late upload changed the new owner's record: %+v %v", record, err)
	}
	next := &workspace.Workspace{Client: client, Owner: identity.Owner, Epoch: identity.Epoch, MaxBytes: w.MaxBytes}
	if _, err := next.UploadAttachment(ctx, session.ID, "new.txt", "text/plain", strings.NewReader("new owner")); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentAttachmentFinalizationRetainsEveryAcceptedUpload(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 20*time.Second)
	defer cancel()
	client, _ := service(t, memory.New(), memory.New())
	w := &workspace.Workspace{Client: client, Owner: "brain", Epoch: 1, MaxBytes: 16 << 20}
	session := core.Session{Tenant: "tenant", ID: "concurrent-uploads", Status: "idle"}
	if err := w.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	const count = 32
	start := make(chan struct{})
	results := make(chan attachmentResult, count)
	var workers sync.WaitGroup
	for n := range count {
		workers.Go(func() {
			<-start
			name := fmt.Sprintf("upload-%02d.txt", n)
			item, err := w.UploadAttachment(ctx, session.ID, name, "text/plain", strings.NewReader(name))
			results <- attachmentResult{item, err}
		})
	}
	close(start)
	workers.Wait()
	close(results)
	seen := make(map[string]bool)
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		item, err := w.Attachment(ctx, session.ID, result.item.Reference)
		if err != nil {
			t.Fatal(err)
		}
		if seen[item.Reference] {
			t.Fatal("distinct uploads returned the same reference")
		}
		seen[item.Reference] = true
		var content bytes.Buffer
		if err := w.DownloadAttachment(ctx, session.ID, item, &content); err != nil || content.String() != item.Name {
			t.Fatalf("accepted upload changed or disappeared: %q %v", content.String(), err)
		}
	}
	if len(seen) != count {
		t.Fatalf("accepted uploads were lost: %d of %d", len(seen), count)
	}
}

type attachmentTransport func(*http.Request) (*http.Response, error)

func (f attachmentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestIndependentWorkspacesRejectConflictingAttachmentFinalization(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.WithTenant(context.Background(), "tenant"), 15*time.Second)
	defer cancel()
	client, records := service(t, memory.New(), memory.New())
	first := &workspace.Workspace{Client: client, Owner: "brain", Epoch: 1, MaxBytes: 16 << 20}
	second := &workspace.Workspace{Client: client, Owner: first.Owner, Epoch: first.Epoch, MaxBytes: first.MaxBytes}
	session := core.Session{Tenant: "tenant", ID: "independent-finalizers", Status: "idle"}
	if err := first.Create(ctx, session); err != nil {
		t.Fatal(err)
	}
	ready := make(chan uint64, 2)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	client.HTTP = &http.Client{Transport: attachmentTransport(func(r *http.Request) (*http.Response, error) {
		body, err := r.GetBody()
		if err != nil {
			r.Body.Close()
			return nil, err
		}
		var input api.Request
		err = json.NewDecoder(body).Decode(&input)
		body.Close()
		if err != nil {
			r.Body.Close()
			return nil, err
		}
		if input.Operation == "session.put" {
			ready <- input.ExpectedRevision
			select {
			case <-gate:
			case <-r.Context().Done():
				r.Body.Close()
				return nil, r.Context().Err()
			}
		}
		return transport.RoundTrip(r)
	})}
	results := make(chan attachmentResult, 2)
	var workers sync.WaitGroup
	for n, w := range []*workspace.Workspace{first, second} {
		workers.Go(func() {
			content := fmt.Sprintf("independent-%d", n)
			item, err := w.UploadAttachment(ctx, session.ID, content+".txt", "text/plain", strings.NewReader(content))
			results <- attachmentResult{item, err}
		})
	}
	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		release()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("independent uploads did not stop")
		}
	})
	var revision uint64
	for n := range 2 {
		select {
		case got := <-ready:
			if got == 0 || (n > 0 && got != revision) {
				t.Fatalf("finalizers did not reach the same existing revision: %d, %d", revision, got)
			}
			revision = got
		case <-ctx.Done():
			t.Fatal("both uploads did not reach finalization")
		}
	}
	release()
	<-done
	close(results)
	var accepted, conflicted int
	for result := range results {
		switch {
		case result.err == nil:
			accepted++
			if _, err := first.Attachment(ctx, session.ID, result.item.Reference); err != nil {
				t.Fatal("accepted attachment was lost:", err)
			}
		case core.ErrorCode(result.err) == core.Conflict:
			conflicted++
			if _, err := first.Attachment(ctx, session.ID, result.item.Reference); core.ErrorCode(err) != core.NotFound {
				t.Fatalf("conflicting upload became message-addressable: %v", err)
			}
		default:
			t.Fatal(result.err)
		}
	}
	identity := api.Identity{Tenant: session.Tenant, Session: session.ID, Owner: first.Owner, Epoch: first.Epoch}
	record, err := records.Get(ctx, identity)
	if err != nil || record.Revision != revision+1 || accepted != 1 || conflicted != 1 {
		t.Fatalf("finalizations were not one conditional commit: accepted=%d conflicted=%d revision=%d error=%v", accepted, conflicted, record.Revision, err)
	}
}
