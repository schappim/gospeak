package main

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Relay to a listening device through S3.
//
// gospeak normally plays on the machine it runs on. That is no use when the
// person it is speaking to is somewhere else, driving this machine from a
// phone. S3 has no way to push to a phone or to hold a connection open, so the
// two sides leave each other small objects in a bucket:
//
//	listening        written by the phone every few seconds while it wants audio
//	clips/<name>.mp3 written here, collected and deleted by the phone
//
// If the phone's marker is fresh the clip goes to the bucket instead of the
// speakers. Everything else — no marker, a stale one, no credentials, S3 out of
// reach, a clip nobody collects — ends in playing locally, exactly as a gospeak
// without this would have.

const (
	relayListeningKey = "listening"
	relayClipPrefix   = "clips/"
)

// Timings are vars so tests can run without real waits.
var (
	// The phone rewrites its marker every 15 seconds; three missed in a row
	// means it has stopped listening.
	relayFreshness = 45 * time.Second
	// How long a clip may sit in the bucket before gospeak takes it back and
	// plays it here instead. The phone looks every two seconds.
	relayPickupWait   = 10 * time.Second
	relayPollInterval = 200 * time.Millisecond
	// Asking whether anyone is listening happens before every local playback,
	// so it must never hold one up for long.
	relayCheckTimeout  = 3 * time.Second
	relayUploadTimeout = 30 * time.Second
)

// relayEndpoint builds the bucket's base URL. A package var so tests can point
// it at an httptest server.
var relayEndpoint = func(bucket, region string) string {
	return fmt.Sprintf("https://%s.s3.%s.amazonaws.com", bucket, region)
}

// relayConfig is the "s3" block of the config file. It names where to send and
// which AWS profile to sign with; the keys themselves stay out of this file,
// like every other credential gospeak uses.
type relayConfig struct {
	Bucket  string `json:"bucket"`
	Region  string `json:"region"`
	Profile string `json:"profile,omitempty"`
}

func (r *relayConfig) validate() error {
	if r.Bucket == "" {
		return errors.New(`"s3" needs a "bucket"`)
	}
	if r.Region == "" {
		return errors.New(`"s3" needs a "region"`)
	}
	return nil
}

type awsCredentials struct {
	keyID, secret, token string
}

// loadAWSCredentials finds keys the way the AWS tools do, as far as gospeak
// needs: a profile named in the config file wins, then the environment, then
// the profile AWS_PROFILE names (or "default") in the shared credentials file.
func loadAWSCredentials(profile string, getenv func(string) string) (awsCredentials, error) {
	if profile == "" {
		if id, secret := getenv("AWS_ACCESS_KEY_ID"), getenv("AWS_SECRET_ACCESS_KEY"); id != "" && secret != "" {
			return awsCredentials{id, secret, getenv("AWS_SESSION_TOKEN")}, nil
		}
		profile = getenv("AWS_PROFILE")
		if profile == "" {
			profile = "default"
		}
	}
	path := getenv("AWS_SHARED_CREDENTIALS_FILE")
	if path == "" {
		home, err := userHomeDir()
		if err != nil {
			return awsCredentials{}, fmt.Errorf("no home directory to look for AWS credentials in: %w", err)
		}
		path = filepath.Join(home, ".aws", "credentials")
	}
	file, err := os.Open(path)
	if err != nil {
		return awsCredentials{}, fmt.Errorf("reading AWS credentials: %w", err)
	}
	defer file.Close()

	var creds awsCredentials
	inProfile := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inProfile = strings.TrimSpace(line[1:len(line)-1]) == profile
			continue
		}
		name, value, found := strings.Cut(line, "=")
		if !inProfile || !found {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "aws_access_key_id":
			creds.keyID = value
		case "aws_secret_access_key":
			creds.secret = value
		case "aws_session_token":
			creds.token = value
		}
	}
	if err := scanner.Err(); err != nil {
		return awsCredentials{}, fmt.Errorf("reading AWS credentials: %w", err)
	}
	if creds.keyID == "" || creds.secret == "" {
		return awsCredentials{}, fmt.Errorf("no AWS keys for profile %q in %s", profile, path)
	}
	return creds, nil
}

type relayClient struct {
	base   string
	region string
	creds  awsCredentials
	now    func() time.Time
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

// sign adds AWS Signature Version 4 headers to a request for S3. Done by hand:
// the AWS SDK is several times the size of the rest of gospeak, for four calls.
func (c *relayClient) sign(req *http.Request, body []byte) {
	now := c.now().UTC()
	stamp := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	payloadHash := sha256Hex(body)

	req.Header.Set("x-amz-date", stamp)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	names := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	values := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           stamp,
	}
	if c.creds.token != "" {
		req.Header.Set("x-amz-security-token", c.creds.token)
		names = append(names, "x-amz-security-token")
		values["x-amz-security-token"] = c.creds.token
	}
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + values[name] + "\n")
	}
	signedHeaders := strings.Join(names, ";")

	canonical := strings.Join([]string{
		req.Method,
		req.URL.EscapedPath(),
		req.URL.Query().Encode(),
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := day + "/" + c.region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	key := hmacSHA256([]byte("AWS4"+c.creds.secret), day)
	key = hmacSHA256(key, c.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, toSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.creds.keyID, scope, signedHeaders, signature))
}

// do sends one signed request and returns the response with its body already
// read and closed.
func (c *relayClient) do(method, key string, body []byte, contentType string, timeout time.Duration) (*http.Response, error) {
	target := c.base + "/" + (&url.URL{Path: key}).EscapedPath()
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	c.sign(req, body)
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	return resp, nil
}

// listenerWaiting reports whether a device has said, recently enough, that it
// wants audio. Recent is judged on S3's clock alone — when the marker was
// written against when S3 answered — so a wrong clock here or on the phone
// cannot make a dead marker look alive.
func (c *relayClient) listenerWaiting() (bool, error) {
	return c.markerFresh(relayListeningKey)
}

// newClipStem names one message: millisecond time first, so a listing returns
// clips in the order sent, then something random, then after a dot a label
// saying who is speaking, for the device to show.
func newClipStem(now time.Time, label string) string {
	random := make([]byte, 4)
	rand.Read(random)
	stem := fmt.Sprintf("%s%013d-%s", relayClipPrefix, now.UnixMilli(), hex.EncodeToString(random))
	if label = relayLabel(label); label != "" {
		stem += "." + label
	}
	return stem
}

// relayLabel reduces a label to what is safe in an object name and cannot be
// mistaken for the rest of it: lower-case letters, digits, hyphens and underscores.
func relayLabel(label string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(label)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			out.WriteRune(r)
		default:
			out.WriteByte('-')
		}
	}
	cleaned := strings.Trim(out.String(), "-")
	if len(cleaned) > 40 {
		cleaned = cleaned[:40]
	}
	return cleaned
}

func (c *relayClient) upload(key string, audio []byte) error {
	resp, err := c.do(http.MethodPut, key, audio, "audio/mpeg", relayUploadTimeout)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("S3 answered %d to the upload: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	return nil
}

// collected waits for the phone to take the clip, which it shows by deleting
// it. A clip still there at the end is removed, so it cannot play later when
// it has also been played here.
func (c *relayClient) collected(key string) bool {
	deadline := time.Now().Add(relayPickupWait)
	for {
		resp, err := c.do(http.MethodHead, key, nil, "", relayCheckTimeout)
		if err == nil && resp.StatusCode == http.StatusNotFound {
			return true
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(relayPollInterval)
	}
	c.do(http.MethodDelete, key, nil, "", relayCheckTimeout)
	return false
}

// relayToListener sends the audio to a listening device and reports whether it
// got there. False always means "play it here": a relay that cannot be reached
// must never be the reason nothing was heard.
func relayToListener(cfg *relayConfig, label string, audio []byte, stderr io.Writer, getenv func(string) string) bool {
	client, err := newRelayClient(cfg, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: S3 relay skipped: %v\n", err)
		return false
	}

	waiting, err := client.listenerWaiting()
	if err != nil {
		fmt.Fprintf(stderr, "Warning: S3 relay skipped: %v\n", err)
		return false
	}
	if !waiting {
		return false
	}
	key := newClipStem(time.Now(), label) + ".mp3"
	if err := client.upload(key, audio); err != nil {
		fmt.Fprintf(stderr, "Warning: could not send to the listening device, playing here: %v\n", err)
		return false
	}
	if !client.collected(key) {
		fmt.Fprintln(stderr, "The listening device did not collect the audio, playing here")
		return false
	}
	fmt.Fprintln(stderr, "Played on the listening device")
	return true
}

// Streaming to a listening device.
//
// Sending one finished MP3 means nothing is heard until every word has been
// synthesised, which for a minute of speech is most of ten seconds. A listener
// collects clips in name order and plays them back to back, so instead the text
// is cut at sentence ends, the pieces are synthesised side by side, and each is
// uploaded as soon as it and everything before it is ready. The first piece is
// a single sentence, so it is on its way in about the time one short request
// takes. Text arriving on stdin is cut as it arrives: a program still writing
// its sentences can be heard saying the first while it works out the last.

const (
	// A first piece shorter than this is too small to be worth a clip of its own.
	streamFirstMin = 20
	// Later pieces run to the first sentence end past this, so the voice keeps
	// its flow across a few sentences rather than restarting on every one.
	streamLaterMin = 160
	// Pieces synthesised at once.
	streamParallel = 4
)

// nextPiece cuts the next piece to speak off the front of pending: everything
// up to the first sentence end at or after min characters. With nothing more
// to come, whatever is left is the last piece.
func nextPiece(pending string, min int, finished bool) (piece, rest string, ok bool) {
	for i := 0; i < len(pending)-1; i++ {
		if i+1 < min {
			continue
		}
		end := pending[i] == '.' || pending[i] == '!' || pending[i] == '?'
		next := pending[i+1]
		if end && (next == ' ' || next == '\n' || next == '\t' || next == '\r') {
			if piece := strings.TrimSpace(pending[:i+1]); piece != "" {
				return piece, pending[i+1:], true
			}
		}
	}
	if finished {
		if piece := strings.TrimSpace(pending); piece != "" {
			return piece, "", true
		}
	}
	return "", pending, false
}

type streamJob struct {
	done  chan struct{}
	audio []byte
	err   error
}

// relayStream reads text, and sends it to the listening device piece by piece.
// It reports whether the device got it. If the device never collects the first
// piece, nothing has been heard yet: the whole text is handed back so it can be
// spoken here instead.
func relayStream(c *relayClient, label string, src io.Reader, synth func(string) ([]byte, error), stderr io.Writer) (delivered bool, text string, err error) {
	started := time.Now()
	jobs := make(chan *streamJob, 256)
	var whole strings.Builder
	var readErr error
	slots := make(chan struct{}, streamParallel)

	go func() {
		defer close(jobs)
		emit := func(piece string) {
			job := &streamJob{done: make(chan struct{})}
			jobs <- job
			go func() {
				slots <- struct{}{}
				job.audio, job.err = synth(piece)
				<-slots
				close(job.done)
			}()
		}
		pending, first := "", true
		cut := func(finished bool) {
			for {
				min := streamLaterMin
				if first {
					min = streamFirstMin
				}
				piece, rest, ok := nextPiece(pending, min, finished)
				if !ok {
					return
				}
				pending, first = rest, false
				emit(piece)
			}
		}
		buffer := make([]byte, 4096)
		for {
			n, err := src.Read(buffer)
			if n > 0 {
				whole.Write(buffer[:n])
				pending += string(buffer[:n])
				cut(false)
			}
			if err != nil {
				if err != io.EOF {
					readErr = err
				}
				cut(true)
				return
			}
		}
	}()

	// One name stem for the whole message, so its pieces sort together and in order.
	stem := newClipStem(started, label)
	sent := 0
	var firstHeard time.Duration
	for job := range jobs {
		<-job.done
		if job.err != nil {
			for range jobs { // let the reader finish
			}
			if sent == 0 {
				return false, whole.String(), nil // nothing heard yet: the usual path reports the error
			}
			return false, "", fmt.Errorf("after %d parts: %w", sent, job.err)
		}
		key := fmt.Sprintf("%s-%03d.mp3", stem, sent)
		if err := c.upload(key, job.audio); err != nil {
			for range jobs {
			}
			if sent == 0 {
				fmt.Fprintf(stderr, "Warning: could not send to the listening device, playing here: %v\n", err)
				return false, whole.String(), nil
			}
			return false, "", fmt.Errorf("after %d parts: %w", sent, err)
		}
		if sent == 0 {
			if !c.collected(key) {
				for range jobs {
				}
				fmt.Fprintln(stderr, "The listening device did not collect the audio, playing here")
				return false, whole.String(), nil
			}
			firstHeard = time.Since(started)
		}
		sent++
	}
	if readErr != nil {
		return false, "", fmt.Errorf("reading stdin: %w", readErr)
	}
	if sent == 0 {
		return false, "", nil // no text at all
	}
	fmt.Fprintf(stderr, "Played on the listening device (%d parts, first collected after %.1fs)\n", sent, firstHeard.Seconds())
	return true, "", nil
}

// newRelayClient builds a client for the configured bucket, or explains why not.
func newRelayClient(cfg *relayConfig, getenv func(string) string) (*relayClient, error) {
	creds, err := loadAWSCredentials(cfg.Profile, getenv)
	if err != nil {
		return nil, err
	}
	return &relayClient{base: relayEndpoint(cfg.Bucket, cfg.Region), region: cfg.Region, creds: creds, now: time.Now}, nil
}

// markerFresh reports whether a device is keeping the named marker up to date.
func (c *relayClient) markerFresh(name string) (bool, error) {
	resp, err := c.do(http.MethodHead, name, nil, "", relayCheckTimeout)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("S3 answered %d to the check for %q", resp.StatusCode, name)
	}
	written, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err != nil {
		return false, fmt.Errorf("marker %q has no usable date: %w", name, err)
	}
	answered, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return false, fmt.Errorf("S3 response has no usable date: %w", err)
	}
	return answered.Sub(written) < relayFreshness, nil
}
