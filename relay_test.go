package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBucket is just enough of S3 for the relay: objects by path, with the
// dates the listening check reads.
type fakeBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	written map[string]time.Time
	// collect deletes a clip as soon as it lands, as a listening phone would.
	collect bool
	// failPut makes uploads fail, as a bucket that has gone away would.
	failPut  bool
	requests []string
}

func newFakeBucket() *fakeBucket {
	return &fakeBucket{objects: map[string][]byte{}, written: map[string]time.Time{}}
}

func (b *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/")
	b.requests = append(b.requests, r.Method+" "+key)
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDTEST/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodPut:
		if b.failPut {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		if !b.collect || !strings.HasPrefix(key, relayClipPrefix) {
			b.objects[key] = body
			b.written[key] = time.Now()
		} else {
			b.objects["collected"] = body
		}
	case http.MethodHead:
		if _, ok := b.objects[key]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Last-Modified", b.written[key].UTC().Format(http.TimeFormat))
	case http.MethodDelete:
		delete(b.objects, key)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (b *fakeBucket) put(key string, age time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = []byte("1")
	b.written[key] = time.Now().Add(-age)
}

func (b *fakeBucket) clips() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for key := range b.objects {
		if strings.HasPrefix(key, relayClipPrefix) {
			count++
		}
	}
	return count
}

// relayHarness serves a fake OpenAI and a fake bucket, writes a config file
// naming the bucket, and shortens the waits.
func relayHarness(t *testing.T, bucket *fakeBucket) (configPath string, played *[][]byte) {
	t.Helper()
	speech := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte{0xFF, 0xFB, 'R', 'L'})
	}))
	t.Cleanup(speech.Close)
	t.Cleanup(swapURL(&openAIAPIURL, speech.URL))

	s3 := httptest.NewServer(bucket)
	t.Cleanup(s3.Close)
	originalEndpoint := relayEndpoint
	relayEndpoint = func(string, string) string { return s3.URL }
	originalWait, originalPoll := relayPickupWait, relayPollInterval
	relayPickupWait, relayPollInterval = 60*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() {
		relayEndpoint = originalEndpoint
		relayPickupWait, relayPollInterval = originalWait, originalPoll
	})

	configPath = filepath.Join(t.TempDir(), "gospeak.json")
	if err := os.WriteFile(configPath, []byte(`{"s3": {"bucket": "b", "region": "ap-southeast-2"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	captured, restore := stubAudio()
	t.Cleanup(restore)
	return configPath, captured
}

var relayEnv = map[string]string{
	"OPENAI_API_KEY":        "k",
	"AWS_ACCESS_KEY_ID":     "AKIDTEST",
	"AWS_SECRET_ACCESS_KEY": "secret",
}

func TestRelay_ListenerGetsTheAudioAndNothingPlaysHere(t *testing.T) {
	bucket := newFakeBucket()
	bucket.collect = true
	bucket.put(relayListeningKey, 5*time.Second)
	config, played := relayHarness(t, bucket)

	code, stderr := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 {
		t.Fatalf("exit code = %d, stderr=%q", code, stderr)
	}
	if len(*played) != 0 {
		t.Fatalf("played locally %d times, want 0", len(*played))
	}
	if got := bucket.objects["collected"]; !bytesEqual(got, []byte{0xFF, 0xFB, 'R', 'L'}) {
		t.Fatalf("the phone collected %x, want the synthesised audio", got)
	}
	if !strings.Contains(stderr, "Played on the listening device") {
		t.Errorf("expected a note that the device played it, got %q", stderr)
	}
}

func TestRelay_NoListenerPlaysHereAndUploadsNothing(t *testing.T) {
	bucket := newFakeBucket()
	config, played := relayHarness(t, bucket)

	code, stderr := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 {
		t.Fatalf("code=%d played=%d, want 0 and 1, stderr=%q", code, len(*played), stderr)
	}
	for _, request := range bucket.requests {
		if strings.HasPrefix(request, "PUT") {
			t.Fatalf("uploaded with nobody listening: %v", bucket.requests)
		}
	}
}

func TestRelay_StaleListenerPlaysHere(t *testing.T) {
	bucket := newFakeBucket()
	bucket.put(relayListeningKey, 5*time.Minute)
	config, played := relayHarness(t, bucket)

	code, _ := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 || bucket.clips() != 0 {
		t.Fatalf("code=%d played=%d clips=%d, want 0, 1 and 0", code, len(*played), bucket.clips())
	}
}

func TestRelay_UncollectedClipIsTakenBackAndPlayedHere(t *testing.T) {
	bucket := newFakeBucket()
	bucket.put(relayListeningKey, time.Second) // listening, but never collects
	config, played := relayHarness(t, bucket)

	code, stderr := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 {
		t.Fatalf("code=%d played=%d, want 0 and 1, stderr=%q", code, len(*played), stderr)
	}
	if bucket.clips() != 0 {
		t.Fatalf("an uncollected clip was left in the bucket to play later")
	}
}

func TestRelay_FailedUploadPlaysHere(t *testing.T) {
	bucket := newFakeBucket()
	bucket.put(relayListeningKey, time.Second)
	bucket.failPut = true
	config, played := relayHarness(t, bucket)

	code, stderr := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 {
		t.Fatalf("code=%d played=%d, want 0 and 1, stderr=%q", code, len(*played), stderr)
	}
}

func TestRelay_UnreachableBucketPlaysHere(t *testing.T) {
	bucket := newFakeBucket()
	config, played := relayHarness(t, bucket)
	relayEndpoint = func(string, string) string { return "http://127.0.0.1:1" }

	code, stderr := runCLI(t, []string{"--config", config, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 {
		t.Fatalf("code=%d played=%d, want 0 and 1, stderr=%q", code, len(*played), stderr)
	}
	if !strings.Contains(stderr, "S3 relay skipped") {
		t.Errorf("expected a warning about the relay, got %q", stderr)
	}
}

func TestRelay_MissingCredentialsPlaysHere(t *testing.T) {
	bucket := newFakeBucket()
	bucket.put(relayListeningKey, time.Second)
	config, played := relayHarness(t, bucket)

	code, _ := runCLI(t, []string{"--config", config, "hello"}, "", envMap(map[string]string{
		"OPENAI_API_KEY":              "k",
		"AWS_SHARED_CREDENTIALS_FILE": filepath.Join(t.TempDir(), "none"),
	}))
	if code != 0 || len(*played) != 1 || len(bucket.requests) != 0 {
		t.Fatalf("code=%d played=%d requests=%v, want 0, 1 and none", code, len(*played), bucket.requests)
	}
}

func TestRelay_LocalFlagPlaysHereWithAListener(t *testing.T) {
	bucket := newFakeBucket()
	bucket.collect = true
	bucket.put(relayListeningKey, time.Second)
	config, played := relayHarness(t, bucket)

	code, _ := runCLI(t, []string{"--config", config, "--local", "hello"}, "", envMap(relayEnv))
	if code != 0 || len(*played) != 1 || len(bucket.requests) != 0 {
		t.Fatalf("code=%d played=%d requests=%v, want 0, 1 and none", code, len(*played), bucket.requests)
	}
}

func TestRelay_SavingToAFileAloneDoesNotRelay(t *testing.T) {
	bucket := newFakeBucket()
	bucket.collect = true
	bucket.put(relayListeningKey, time.Second)
	config, _ := relayHarness(t, bucket)

	out := filepath.Join(t.TempDir(), "out.mp3")
	code, _ := runCLI(t, []string{"--config", config, "-o", out, "hello"}, "", envMap(relayEnv))
	if code != 0 || len(bucket.requests) != 0 {
		t.Fatalf("code=%d requests=%v, want 0 and none", code, bucket.requests)
	}
}

func TestLoadConfig_S3NeedsBucketAndRegion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gospeak.json")
	os.WriteFile(path, []byte(`{"s3": {"bucket": "b"}}`), 0600)
	if _, err := loadConfig(path, envMap(nil)); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("expected an error naming the missing region, got %v", err)
	}
}

func TestLoadAWSCredentials_ReadsTheNamedProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	os.WriteFile(path, []byte("[default]\naws_access_key_id = WRONG\naws_secret_access_key = wrong\n\n"+
		"# the relay's own keys\n[gospeak]\naws_access_key_id = RIGHT\naws_secret_access_key=shh\n"), 0600)
	env := envMap(map[string]string{
		"AWS_SHARED_CREDENTIALS_FILE": path,
		// A profile named in the config file beats keys in the environment.
		"AWS_ACCESS_KEY_ID": "ENV", "AWS_SECRET_ACCESS_KEY": "env",
	})
	creds, err := loadAWSCredentials("gospeak", env)
	if err != nil || creds.keyID != "RIGHT" || creds.secret != "shh" {
		t.Fatalf("got %+v, %v", creds, err)
	}
	creds, err = loadAWSCredentials("", env)
	if err != nil || creds.keyID != "ENV" {
		t.Fatalf("with no profile the environment should win, got %+v, %v", creds, err)
	}
}
