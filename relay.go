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
	relayPollInterval = 500 * time.Millisecond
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
	resp, err := c.do(http.MethodHead, relayListeningKey, nil, "", relayCheckTimeout)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("S3 answered %d to the listening check", resp.StatusCode)
	}
	written, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	if err != nil {
		return false, fmt.Errorf("listening marker has no usable date: %w", err)
	}
	answered, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return false, fmt.Errorf("S3 response has no usable date: %w", err)
	}
	return answered.Sub(written) < relayFreshness, nil
}

func newClipKey(now time.Time) string {
	random := make([]byte, 4)
	rand.Read(random)
	// Millisecond time first, so a listing returns clips in the order sent.
	return fmt.Sprintf("%s%013d-%s.mp3", relayClipPrefix, now.UnixMilli(), hex.EncodeToString(random))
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
func relayToListener(cfg *relayConfig, audio []byte, stderr io.Writer, getenv func(string) string) bool {
	creds, err := loadAWSCredentials(cfg.Profile, getenv)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: S3 relay skipped: %v\n", err)
		return false
	}
	client := &relayClient{base: relayEndpoint(cfg.Bucket, cfg.Region), region: cfg.Region, creds: creds, now: time.Now}

	waiting, err := client.listenerWaiting()
	if err != nil {
		fmt.Fprintf(stderr, "Warning: S3 relay skipped: %v\n", err)
		return false
	}
	if !waiting {
		return false
	}
	key := newClipKey(time.Now())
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
