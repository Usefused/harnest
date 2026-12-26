// Package llm implements a native AWS Bedrock Converse and ConverseStream client with stdlib SigV4 signing.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

func init() {
	RegisterModelProvider("bedrock", func(cfg ModelConfig, hc *http.Client) (Client, error) {
		return NewBedrockClient(cfg, hc), nil
	})
}

// BedrockClient invokes AWS Bedrock Runtime Converse and ConverseStream APIs signed with AWS SigV4.
type BedrockClient struct {
	cfg        ModelConfig
	httpClient *http.Client
	now        func() time.Time
}

// awsCredentials holds temporary or static IAM credentials used to sign Bedrock requests.
type awsCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// NewBedrockClient creates a BedrockClient backed by hc or a default streaming HTTP client.
func NewBedrockClient(cfg ModelConfig, hc *http.Client) *BedrockClient {
	// Fall back to a long-timeout HTTP client when callers omit one.
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	return &BedrockClient{cfg: cfg, httpClient: hc, now: time.Now}
}

// Stream calls Bedrock ConverseStream (or handles JSON Converse responses) and emits canonical StreamEvents.
func (c *BedrockClient) Stream(ctx context.Context, req StreamRequest, emit contract.EmitFunc) (StreamResult, error) {
	cfg := mergeBedrockConfig(c.cfg, req.Model)
	region := resolveBedrockRegion(cfg)
	creds, err := resolveAWSCredentialsWithClient(ctx, cfg, c.httpClient)
	// Fail fast before opening a socket when IAM credentials are absent.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := buildBedrockEndpoint(cfg, region, true)
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		return c.newSignedRequest(ctx, endpoint, region, creds, req)
	})
	// Propagate HTTP, retry-exhaustion, or signing failures directly.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeBedrockResponse(resp, emit)
}

// Converse calls the non-streaming Bedrock Converse endpoint and returns an aggregated StreamResult.
func (c *BedrockClient) Converse(ctx context.Context, req StreamRequest) (StreamResult, error) {
	cfg := mergeBedrockConfig(c.cfg, req.Model)
	region := resolveBedrockRegion(cfg)
	creds, err := resolveAWSCredentialsWithClient(ctx, cfg, c.httpClient)
	// Reject non-streaming calls early when no IAM credentials can be resolved.
	if err != nil {
		return StreamResult{}, err
	}
	endpoint := buildBedrockEndpoint(cfg, region, false)
	resp, err := doJSONWithRetry(ctx, c.httpClient, cfg, func() (*http.Request, error) {
		return c.newSignedRequest(ctx, endpoint, region, creds, req)
	})
	// Propagate terminal HTTP or signing failures.
	if err != nil {
		return StreamResult{}, err
	}
	defer resp.Body.Close()
	return decodeBedrockJSON(resp.Body)
}

// newSignedRequest builds, lifecycle-transforms, and SigV4-signs one Bedrock HTTP POST request.
func (c *BedrockClient) newSignedRequest(ctx context.Context, endpoint, region string, creds awsCredentials, req StreamRequest) (*http.Request, error) {
	bodyMap := buildBedrockPayload(req)
	httpReq, err := http.NewRequest(http.MethodPost, endpoint, nil)
	// Surface malformed endpoint URLs before signing.
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/vnd.amazon.eventstream, text/event-stream, application/json")
	applyCustomHeaders(httpReq, req.Model.Headers)
	httpReq, err = finalizeRequestWithLifecycle(ctx, req.Model, httpReq, bodyMap)
	// Abort before signing if lifecycle BeforeRequest rejected or failed marshaling.
	if err != nil {
		return nil, err
	}
	raw, err := readReplayableBody(httpReq)
	// Ensure exact serialized payload bytes are hashed for SigV4 signature calculation.
	if err != nil {
		return nil, err
	}
	if err := signBedrockRequest(httpReq, raw, creds, region, "bedrock", c.now().UTC()); err != nil {
		return nil, err
	}
	return httpReq, nil
}

// readReplayableBody reads serialized request bytes and reattaches them for HTTP transmission.
func readReplayableBody(req *http.Request) ([]byte, error) {
	// Return empty bytes when a request carries no body reader.
	if req.Body == nil {
		return nil, nil
	}
	raw, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	// Surface read failures before computing request signatures.
	if err != nil {
		return nil, err
	}
	attachRequestBytes(req, raw)
	return raw, nil
}

// mergeBedrockConfig overlays per-request model fields onto the client's default configuration.
func mergeBedrockConfig(base, reqCfg ModelConfig) ModelConfig {
	out := reqCfg
	// Preserve client defaults when per-request config omits cloud-specific fields.
	out.BaseURL = firstNonEmpty(reqCfg.BaseURL, base.BaseURL)
	out.Model = firstNonEmpty(reqCfg.Model, base.Model)
	out.BedrockRegion = firstNonEmpty(reqCfg.BedrockRegion, base.BedrockRegion)
	out.AWSAccessKeyID = firstNonEmpty(reqCfg.AWSAccessKeyID, base.AWSAccessKeyID)
	out.AWSSecretKey = firstNonEmpty(reqCfg.AWSSecretKey, base.AWSSecretKey)
	out.AWSSessionToken = firstNonEmpty(reqCfg.AWSSessionToken, base.AWSSessionToken)
	return out
}

// resolveBedrockRegion determines the AWS signing/endpoint region from config or environment defaults.
func resolveBedrockRegion(cfg ModelConfig) string {
	return firstNonEmpty(cfg.BedrockRegion, firstNonEmpty(os.Getenv("AWS_REGION"), firstNonEmpty(os.Getenv("AWS_DEFAULT_REGION"), "us-east-1")))
}

// resolveAWSCredentials resolves IAM credentials from ModelConfig, env vars, shared INI file, or ECS metadata.
func resolveAWSCredentials(cfg ModelConfig) (awsCredentials, error) {
	return resolveAWSCredentialsWithClient(context.Background(), cfg, &http.Client{Timeout: 2 * time.Second})
}

// resolveAWSCredentialsWithClient resolves IAM credentials with fallback to ~/.aws/credentials and ECS metadata.
func resolveAWSCredentialsWithClient(ctx context.Context, cfg ModelConfig, hc *http.Client) (awsCredentials, error) {
	creds := awsCredentials{
		AccessKeyID:     firstNonEmpty(cfg.AWSAccessKeyID, strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))),
		SecretAccessKey: firstNonEmpty(cfg.AWSSecretKey, strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))),
		SessionToken:    firstNonEmpty(cfg.AWSSessionToken, strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))),
	}
	// Return immediately when explicit config or env keys are complete.
	if creds.AccessKeyID != "" && creds.SecretAccessKey != "" {
		return creds, nil
	}
	// Fall back to shared INI credentials file (~/.aws/credentials or AWS_SHARED_CREDENTIALS_FILE).
	if fileCreds, ok := resolveAWSCredentialsFromFile(); ok {
		return fileCreds, nil
	}
	// Fall back to ECS container task-role metadata when configured via container env vars.
	if ecsCreds, ok := resolveAWSCredentialsFromECS(ctx, hc); ok {
		return ecsCreds, nil
	}
	// Fall back to EKS IRSA web identity token exchange when AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN are set.
	if irsaCreds, ok := resolveAWSCredentialsFromIRSA(ctx, cfg, hc); ok {
		return irsaCreds, nil
	}
	// Fall back to EC2 instance metadata service v2 (IMDSv2).
	if imdsCreds, ok := resolveAWSCredentialsFromIMDSv2(ctx, hc); ok {
		return imdsCreds, nil
	}
	return awsCredentials{}, fmt.Errorf("bedrock requires AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY")
}

// resolveAWSCredentialsFromIRSA exchanges an AWS_WEB_IDENTITY_TOKEN_FILE JWT via STS AssumeRoleWithWebIdentity.
func resolveAWSCredentialsFromIRSA(ctx context.Context, cfg ModelConfig, hc *http.Client) (awsCredentials, bool) {
	token, roleARN, ok := readIRSAInputs()
	if !ok {
		return awsCredentials{}, false
	}
	if hc == nil {
		hc = &http.Client{Timeout: 3 * time.Second}
	}
	endpoint := strings.TrimRight(strings.TrimSpace(os.Getenv("AWS_STS_ENDPOINT")), "/")
	if endpoint == "" {
		endpoint = "https://sts." + resolveBedrockRegion(cfg) + ".amazonaws.com"
	}
	return postSTSWebIdentity(ctx, hc, endpoint, roleARN, token)
}

// readIRSAInputs reads the projected Kubernetes service-account JWT and target role ARN from environment variables.
func readIRSAInputs() (string, string, bool) {
	tokenFile := strings.TrimSpace(os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"))
	roleARN := strings.TrimSpace(os.Getenv("AWS_ROLE_ARN"))
	if tokenFile == "" || roleARN == "" {
		return "", "", false
	}
	tokBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", "", false
	}
	token := strings.TrimSpace(string(tokBytes))
	return token, roleARN, token != ""
}

// postSTSWebIdentity sends an AssumeRoleWithWebIdentity form POST to endpoint and decodes temporary IAM credentials.
func postSTSWebIdentity(ctx context.Context, hc *http.Client, endpoint, roleARN, token string) (awsCredentials, bool) {
	sessionName := firstNonEmpty(strings.TrimSpace(os.Getenv("AWS_ROLE_SESSION_NAME")), "harnest-bedrock")
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {roleARN},
		"RoleSessionName":  {sessionName},
		"WebIdentityToken": {token},
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return awsCredentials{}, false
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return awsCredentials{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return awsCredentials{}, false
	}
	return parseSTSWebIdentityXML(io.LimitReader(resp.Body, 32*1024))
}

// parseSTSWebIdentityXML extracts temporary credentials from an STS AssumeRoleWithWebIdentity XML response.
func parseSTSWebIdentityXML(r io.Reader) (awsCredentials, bool) {
	var parsed struct {
		Result struct {
			Credentials struct {
				AccessKeyID     string `xml:"AccessKeyId"`
				SecretAccessKey string `xml:"SecretAccessKey"`
				SessionToken    string `xml:"SessionToken"`
			} `xml:"Credentials"`
		} `xml:"AssumeRoleWithWebIdentityResult"`
	}
	if err := xml.NewDecoder(r).Decode(&parsed); err != nil {
		return awsCredentials{}, false
	}
	c := parsed.Result.Credentials
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return awsCredentials{}, false
	}
	return awsCredentials{
		AccessKeyID:     c.AccessKeyID,
		SecretAccessKey: c.SecretAccessKey,
		SessionToken:    c.SessionToken,
	}, true
}

// resolveAWSCredentialsFromIMDSv2 retrieves temporary role credentials via EC2 IMDSv2 session tokens.
func resolveAWSCredentialsFromIMDSv2(ctx context.Context, hc *http.Client) (awsCredentials, bool) {
	host := strings.TrimRight(strings.TrimSpace(os.Getenv("AWS_EC2_METADATA_HOST")), "/")
	// Skip network probes when running in environments that disable EC2 metadata explicitly.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AWS_EC2_METADATA_DISABLED")), "true") {
		return awsCredentials{}, false
	}
	if host == "" {
		host = "http://169.254.169.254"
	} else if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
		host = "http://" + host
	}
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second}
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	token, ok := fetchIMDSv2Token(reqCtx, hc, host)
	if !ok {
		return awsCredentials{}, false
	}
	roleName, ok := fetchIMDSv2RoleName(reqCtx, hc, host, token)
	if !ok {
		return awsCredentials{}, false
	}
	return fetchIMDSv2Credentials(reqCtx, hc, host, token, roleName)
}

// fetchIMDSv2Token requests a short-lived IMDSv2 session token via PUT /latest/api/token.
func fetchIMDSv2Token(ctx context.Context, hc *http.Client, host string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, host+"/latest/api/token", nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	resp, err := hc.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", false
	}
	tok := strings.TrimSpace(string(raw))
	return tok, tok != ""
}

// fetchIMDSv2RoleName fetches the attached IAM role name using an IMDSv2 session token.
func fetchIMDSv2RoleName(ctx context.Context, hc *http.Client, host, token string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/latest/meta-data/iam/security-credentials/", nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("X-aws-ec2-metadata-token", token)
	resp, err := hc.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if role := strings.TrimSpace(line); role != "" {
			return role, true
		}
	}
	return "", false
}

// fetchIMDSv2Credentials fetches and decodes temporary IAM credentials for roleName from IMDSv2.
func fetchIMDSv2Credentials(ctx context.Context, hc *http.Client, host, token, roleName string) (awsCredentials, bool) {
	endpoint := host + "/latest/meta-data/iam/security-credentials/" + url.PathEscape(roleName)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return awsCredentials{}, false
	}
	req.Header.Set("X-aws-ec2-metadata-token", token)
	return fetchECSCredentials(hc, req)
}

// resolveAWSCredentialsFromFile reads the active AWS profile from the shared INI credentials file.
func resolveAWSCredentialsFromFile() (awsCredentials, bool) {
	path := strings.TrimSpace(os.Getenv("AWS_SHARED_CREDENTIALS_FILE"))
	// Default to ~/.aws/credentials when no explicit shared credentials file is configured.
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return awsCredentials{}, false
		}
		path = filepath.Join(home, ".aws", "credentials")
	}
	profile := firstNonEmpty(strings.TrimSpace(os.Getenv("AWS_PROFILE")), firstNonEmpty(strings.TrimSpace(os.Getenv("AWS_DEFAULT_PROFILE")), "default"))
	f, err := os.Open(path)
	if err != nil {
		return awsCredentials{}, false
	}
	defer f.Close()
	return parseAWSCredentialsINI(f, profile)
}

// parseAWSCredentialsINI parses key/value IAM credentials for the target profile section from an INI reader.
func parseAWSCredentialsINI(r io.Reader, profile string) (awsCredentials, bool) {
	scanner := bufio.NewScanner(r)
	inSection := false
	var creds awsCredentials
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skip blank lines and INI comment lines.
		if isIgnoredINILine(line) {
			continue
		}
		if sec, ok := parseINISectionHeader(line); ok {
			// Support both "[myprofile]" and "[profile myprofile]" header forms.
			inSection = sec == profile || sec == "profile "+profile
			continue
		}
		if inSection {
			assignAWSCredentialField(&creds, line)
		}
	}
	if creds.AccessKeyID == "" || creds.SecretAccessKey == "" {
		return awsCredentials{}, false
	}
	return creds, true
}

// isIgnoredINILine reports whether an INI line is blank or a comment.
func isIgnoredINILine(line string) bool {
	return line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";")
}

// parseINISectionHeader extracts the trimmed section name when line is enclosed in brackets.
func parseINISectionHeader(line string) (string, bool) {
	if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
		return strings.TrimSpace(line[1 : len(line)-1]), true
	}
	return "", false
}

// assignAWSCredentialField maps a single INI key=value entry onto awsCredentials.
func assignAWSCredentialField(creds *awsCredentials, line string) {
	key, val, ok := strings.Cut(line, "=")
	if !ok {
		return
	}
	trimmedVal := strings.TrimSpace(val)
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "aws_access_key_id":
		creds.AccessKeyID = trimmedVal
	case "aws_secret_access_key":
		creds.SecretAccessKey = trimmedVal
	case "aws_session_token":
		creds.SessionToken = trimmedVal
	}
}

// resolveAWSCredentialsFromECS fetches temporary IAM credentials from ECS task metadata env vars.
func resolveAWSCredentialsFromECS(ctx context.Context, hc *http.Client) (awsCredentials, bool) {
	endpoint, ok := resolveECSCredentialsURL()
	if !ok {
		return awsCredentials{}, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return awsCredentials{}, false
	}
	// Forward optional ECS container authorization token when present.
	if authTok := strings.TrimSpace(os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")); authTok != "" {
		req.Header.Set("Authorization", authTok)
	}
	// Ensure a valid HTTP client even when called via the clientless helper.
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Second}
	}
	return fetchECSCredentials(hc, req)
}

// resolveECSCredentialsURL builds and validates the allowed ECS metadata endpoint URL.
func resolveECSCredentialsURL() (string, bool) {
	if rel := strings.TrimSpace(os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI")); rel != "" {
		// Ensure relative metadata URIs begin with a leading slash.
		if !strings.HasPrefix(rel, "/") {
			rel = "/" + rel
		}
		return "http://169.254.170.2" + rel, true
	}
	full := strings.TrimSpace(os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"))
	if full == "" || !isAllowedECSMetadataURL(full) {
		return "", false
	}
	return full, true
}

// isAllowedECSMetadataURL restricts full ECS credential URIs to loopback hosts or 169.254.170.2 to prevent SSRF.
func isAllowedECSMetadataURL(rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	host := parsed.Hostname()
	// Permit the link-local ECS endpoint and localhost aliases explicitly.
	if host == "169.254.170.2" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// fetchECSCredentials executes the ECS metadata HTTP GET and decodes IAM role credentials.
func fetchECSCredentials(hc *http.Client, req *http.Request) (awsCredentials, bool) {
	resp, err := hc.Do(req)
	if err != nil {
		return awsCredentials{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return awsCredentials{}, false
	}
	var payload struct {
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string `json:"SecretAccessKey"`
		Token           string `json:"Token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024)).Decode(&payload); err != nil {
		return awsCredentials{}, false
	}
	if payload.AccessKeyID == "" || payload.SecretAccessKey == "" {
		return awsCredentials{}, false
	}
	return awsCredentials{
		AccessKeyID:     payload.AccessKeyID,
		SecretAccessKey: payload.SecretAccessKey,
		SessionToken:    payload.Token,
	}, true
}

// buildBedrockEndpoint constructs the Bedrock Runtime Converse or ConverseStream URL.
func buildBedrockEndpoint(cfg ModelConfig, region string, stream bool) string {
	base := strings.TrimRight(cfg.BaseURL, "/")
	// Fall back to the canonical regional AWS Bedrock Runtime host when BaseURL is unset.
	if base == "" {
		base = "https://bedrock-runtime." + region + ".amazonaws.com"
	}
	action := "/converse"
	// Switch endpoint suffix when streaming via ConverseStream.
	if stream {
		action = "/converse-stream"
	}
	return fmt.Sprintf("%s/model/%s%s", base, url.PathEscape(cfg.Model), action)
}

// signBedrockRequest signs req using AWS Signature Version 4 with SHA-256 payload hashing.
func signBedrockRequest(req *http.Request, body []byte, creds awsCredentials, region, service string, now time.Time) error {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	payloadHash := sha256Hex(body)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	// Attach security token header only for temporary STS credentials.
	if creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", creds.SessionToken)
	}
	req.Host = req.URL.Host
	canonHeaders, signedHeaders := buildCanonicalHeaders(req)
	canonicalReq := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL.EscapedPath()),
		canonicalQueryString(req.URL.Query()),
		canonHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, sha256Hex([]byte(canonicalReq))}, "\n")
	sig := hex.EncodeToString(hmacSHA256(deriveSigningKey(creds.SecretAccessKey, dateStamp, region, service), stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", creds.AccessKeyID, scope, signedHeaders, sig))
	return nil
}

// buildCanonicalHeaders constructs sorted lowercase SigV4 canonical headers and the signed headers list.
func buildCanonicalHeaders(req *http.Request) (string, string) {
	keys := []string{"content-type", "host", "x-amz-content-sha256", "x-amz-date"}
	// Include STS session token in the signed header set whenever present.
	if req.Header.Get("X-Amz-Security-Token") != "" {
		keys = append(keys, "x-amz-security-token")
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		val := strings.TrimSpace(req.Header.Get(k))
		// Read Host directly from req.Host since net/http leaves Header["Host"] empty.
		if k == "host" {
			val = strings.TrimSpace(req.Host)
		}
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(val)
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(keys, ";")
}

// canonicalURI normalizes empty paths to "/" for SigV4 canonical requests.
func canonicalURI(escapedPath string) string {
	if escapedPath == "" {
		return "/"
	}
	return escapedPath
}

// canonicalQueryString encodes query parameters in sorted key/value order for SigV4.
func canonicalQueryString(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	return strings.Join(parts, "&")
}

// deriveSigningKey computes the AWS SigV4 HMAC-SHA256 derived signing key chain.
func deriveSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

// hmacSHA256 computes HMAC-SHA256 over data using key.
func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

// sha256Hex returns the lowercase hexadecimal SHA-256 digest of data.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// buildBedrockPayload converts a canonical StreamRequest into a Bedrock Converse JSON body map.
func buildBedrockPayload(req StreamRequest) map[string]any {
	payload := map[string]any{
		"messages": convertBedrockMessages(req.Messages),
	}
	// Attach top-level system prompt blocks when agent instructions exist.
	if req.Instructions != "" {
		payload["system"] = []map[string]any{{"text": req.Instructions}}
	}
	// Attach Converse toolConfig when active tools are declared.
	if len(req.Tools) > 0 {
		payload["toolConfig"] = map[string]any{"tools": convertBedrockTools(req.Tools)}
	}
	if inf := buildBedrockInferenceConfig(req.Model); len(inf) > 0 {
		payload["inferenceConfig"] = inf
	}
	applyBedrockExtras(payload, req)
	return payload
}

// buildBedrockInferenceConfig populates Bedrock inferenceConfig sampling and token limit fields.
func buildBedrockInferenceConfig(cfg ModelConfig) map[string]any {
	inf := map[string]any{}
	if cfg.Temperature != nil {
		inf["temperature"] = *cfg.Temperature
	}
	if cfg.MaxOutputTokens != nil {
		inf["maxTokens"] = *cfg.MaxOutputTokens
	}
	if cfg.TopP != nil {
		inf["topP"] = *cfg.TopP
	}
	return inf
}

// applyBedrockExtras attaches optional outputConfig schema, thinking/reasoning fields, and prompt cache points.
func applyBedrockExtras(payload map[string]any, req StreamRequest) {
	// Include structured output schema via Converse outputConfig when requested.
	if len(req.OutputSchema) > 0 {
		payload["outputConfig"] = map[string]any{
			"textFormat": map[string]any{
				"type": "json_schema",
				"structure": map[string]any{
					"jsonSchema": map[string]any{"name": "output", "schema": req.OutputSchema},
				},
			},
		}
	}
	applyBedrockThinking(payload, req.Model)
	// Append Bedrock Converse cachePoint markers to system and tool blocks when prompt caching is enabled.
	if req.Model.PromptCache {
		if sysSlice, ok := payload["system"].([]map[string]any); ok && len(sysSlice) > 0 {
			payload["system"] = append(sysSlice, map[string]any{"cachePoint": map[string]any{"type": "default"}})
		}
		if toolCfg, ok := payload["toolConfig"].(map[string]any); ok {
			if toolSlice, ok := toolCfg["tools"].([]map[string]any); ok && len(toolSlice) > 0 {
				toolCfg["tools"] = append(toolSlice, map[string]any{"cachePoint": map[string]any{"type": "default"}})
			}
		}
	}
}

// applyBedrockThinking maps tri-state EffectiveThinking and ReasoningEffort into additionalModelRequestFields.
func applyBedrockThinking(payload map[string]any, cfg ModelConfig) {
	extra := map[string]any{}
	if eff := cfg.EffectiveThinking(); eff != nil {
		// Honor explicit ThinkingEnabled=false so callers can disable extended thinking explicitly.
		if *eff {
			budget := 1024
			if cfg.ThinkingBudget != nil && *cfg.ThinkingBudget > 0 {
				budget = *cfg.ThinkingBudget
			}
			extra["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
		} else {
			extra["thinking"] = map[string]any{"type": "disabled"}
		}
	}
	// Forward provider-specific reasoning effort when declared.
	if effort := strings.TrimSpace(cfg.ReasoningEffort); effort != "" {
		extra["reasoning_effort"] = effort
	}
	if len(extra) > 0 {
		payload["additionalModelRequestFields"] = extra
	}
}

// convertBedrockMessages maps canonical messages into Bedrock Converse role/content objects.
func convertBedrockMessages(msgs []contract.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		role, content := convertSingleBedrockMessage(msg)
		if len(content) == 0 {
			continue
		}
		// Coalesce consecutive same-role messages (e.g., parallel tool results).
		if len(out) > 0 && out[len(out)-1]["role"] == role {
			prev := out[len(out)-1]["content"].([]map[string]any)
			out[len(out)-1]["content"] = append(prev, content...)
			continue
		}
		out = append(out, map[string]any{"role": role, "content": content})
	}
	return out
}

// convertSingleBedrockMessage converts one canonical Message into a Bedrock role and content block list.
func convertSingleBedrockMessage(msg contract.Message) (string, []map[string]any) {
	// Encode tool results inside user turns as Bedrock toolResult blocks.
	if msg.Role == "tool" {
		return "user", []map[string]any{{
			"toolResult": map[string]any{
				"toolUseId": msg.ToolCallID,
				"content":   []map[string]any{{"text": formatToolMessageText(msg)}},
			},
		}}
	}
	role := "user"
	if msg.Role == "assistant" {
		role = "assistant"
	}
	blocks := bedrockContent(msg)
	for _, tc := range extractToolCalls(msg) {
		blocks = append(blocks, map[string]any{
			"toolUse": map[string]any{
				"toolUseId": tc.ID,
				"name":      tc.Name,
				"input":     tc.Arguments,
			},
		})
	}
	return role, blocks
}

// bedrockContent keeps user attachments ordered while retaining the existing text and tool paths.
func bedrockContent(msg contract.Message) []map[string]any {
	var blocks []map[string]any
	// Only user messages can carry native media blocks.
	if msg.Role != "user" || !hasMultimodalParts(msg) {
		// Omit empty text on assistant tool-call messages.
		if text := messageText(msg); text != "" {
			blocks = append(blocks, map[string]any{"text": text})
		}
		return blocks
	}
	hasText, hasDocument := false, false
	// Preserve the relative positions of text, files, and tool-readable references.
	for i, p := range msg.Content {
		// Only the active invocation has bytes. Later turns receive ordinary placeholders.
		if block := bedrockMediaBlock(p, i); block != nil {
			blocks = append(blocks, block)
			hasDocument = hasDocument || block["document"] != nil
		} else if text := toolPartText(p); text != "" {
			// Reuse the common safe fallback for references and expired media.
			hasText = true
			blocks = append(blocks, map[string]any{"text": text})
		}
	}
	// Converse requires a companion text block even for a document-only user turn.
	if hasDocument && !hasText {
		blocks = append(blocks, map[string]any{"text": "[Attached document]"})
	}
	return blocks
}

// bedrockMediaBlock encodes one verified inline source using Converse's tagged block format.
func bedrockMediaBlock(part contract.ContentPart, index int) map[string]any {
	// Empty payloads represent historical media and must stay byte-free.
	if part.Base64 == "" {
		return nil
	}
	_, format, _ := strings.Cut(part.MimeType, "/")
	kind := part.Type
	source := map[string]any{"bytes": part.Base64}
	// Keep the user-controlled filename out of the restricted document name field.
	switch kind {
	case "file":
		return map[string]any{"document": map[string]any{"name": fmt.Sprintf("Attachment %d", index+1), "format": format, "source": source}}
	case "image", "video", "audio":
		format = strings.TrimPrefix(format, "x-")
		return map[string]any{kind: map[string]any{"format": format, "source": source}}
	default:
		return nil
	}
}

// convertBedrockTools converts canonical ToolSchemas into Bedrock toolSpec entries.
func convertBedrockTools(tools []contract.ToolSchema) []map[string]any {
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.InputSchema
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		out = append(out, map[string]any{
			"toolSpec": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": map[string]any{"json": schema},
			},
		})
	}
	return out
}

// bedrockAccumulator aggregates ConverseStream text, reasoning, toolUse, and usage events.
type bedrockAccumulator struct {
	emit      contract.EmitFunc
	text      strings.Builder
	reasoning strings.Builder
	blocks    map[int]*ToolCall
	order     []int
	usage     Usage
}

// decodeBedrockResponse selects eventstream, SSE, or JSON decoding based on Content-Type.
func decodeBedrockResponse(resp *http.Response, emit contract.EmitFunc) (StreamResult, error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	// Handle non-streaming JSON responses cleanly when endpoints return application/json.
	if strings.Contains(ct, "application/json") {
		return decodeBedrockJSON(resp.Body)
	}
	acc := &bedrockAccumulator{emit: emit, blocks: make(map[int]*ToolCall)}
	// Decode SSE frames for proxy/test endpoints; otherwise decode AWS binary eventstream.
	if strings.Contains(ct, "text/event-stream") {
		if err := readSSE(resp.Body, acc.handleSSE); err != nil {
			return StreamResult{}, err
		}
		return acc.result(), nil
	}
	if err := readEventStream(resp.Body, acc.handleEventPayload); err != nil {
		return StreamResult{}, err
	}
	return acc.result(), nil
}

// handleSSE forwards one SSE frame's JSON payload into the Bedrock accumulator.
func (a *bedrockAccumulator) handleSSE(frame sseFrame) error {
	trimmed := strings.TrimSpace(frame.Data)
	if trimmed == "" || trimmed == "[DONE]" {
		return nil
	}
	return a.handleEventPayload(frame.Event, []byte(trimmed))
}

// readEventStream decodes AWS application/vnd.amazon.eventstream binary frames until EOF.
func readEventStream(r io.Reader, fn func(eventType string, payload []byte) error) error {
	var prelude [12]byte
	for {
		_, err := io.ReadFull(r, prelude[:])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read bedrock eventstream prelude: %w", err)
		}
		totalLen := binary.BigEndian.Uint32(prelude[0:4])
		headersLen := binary.BigEndian.Uint32(prelude[4:8])
		// Reject malformed frame lengths smaller than prelude (12) + message CRC (4).
		if totalLen < 16 || totalLen < 16+headersLen {
			return fmt.Errorf("invalid bedrock eventstream frame length %d", totalLen)
		}
		rest := make([]byte, totalLen-12)
		if _, err := io.ReadFull(r, rest); err != nil {
			return fmt.Errorf("read bedrock eventstream frame: %w", err)
		}
		evType := extractEventStreamType(rest[:headersLen])
		payload := rest[headersLen : len(rest)-4]
		if err := fn(evType, payload); err != nil {
			return err
		}
	}
}

// extractEventStreamType pulls the ":event-type" string header from an AWS eventstream header block.
func extractEventStreamType(hdr []byte) string {
	idx := 0
	for idx < len(hdr) {
		nameLen := int(hdr[idx])
		idx++
		// Require room for the header name plus its 1-byte value type tag.
		if idx+nameLen >= len(hdr) {
			return ""
		}
		name := string(hdr[idx : idx+nameLen])
		idx += nameLen
		hdrType := hdr[idx]
		idx++
		nextIdx, strVal, ok := skipEventStreamHeaderValue(hdr, idx, hdrType)
		if !ok {
			return ""
		}
		idx = nextIdx
		// Return the string value once the :event-type header is found.
		if hdrType == 7 && name == ":event-type" {
			return strVal
		}
	}
	return ""
}

// skipEventStreamHeaderValue advances past any AWS eventstream header value type and returns string values for type 7.
func skipEventStreamHeaderValue(hdr []byte, idx int, hdrType byte) (int, string, bool) {
	switch hdrType {
	case 0, 1: // bool true/false carry zero payload bytes
		return idx, "", true
	case 2: // 8-bit integer
		return advanceFixedHeader(len(hdr), idx, 1)
	case 3: // 16-bit integer
		return advanceFixedHeader(len(hdr), idx, 2)
	case 4: // 32-bit integer
		return advanceFixedHeader(len(hdr), idx, 4)
	case 5, 8: // 64-bit integer or timestamp
		return advanceFixedHeader(len(hdr), idx, 8)
	case 9: // UUID
		return advanceFixedHeader(len(hdr), idx, 16)
	case 6, 7: // byte_array or UTF-8 string with 2-byte big-endian length prefix
		return readLengthPrefixedHeader(hdr, idx, hdrType == 7)
	default:
		return 0, "", false
	}
}

// advanceFixedHeader bounds-checks and skips a fixed-width AWS eventstream header payload.
func advanceFixedHeader(total, idx, size int) (int, string, bool) {
	if idx+size > total {
		return 0, "", false
	}
	return idx + size, "", true
}

// readLengthPrefixedHeader skips a 2-byte length-prefixed header value, returning text only for string type 7.
func readLengthPrefixedHeader(hdr []byte, idx int, asString bool) (int, string, bool) {
	if idx+2 > len(hdr) {
		return 0, "", false
	}
	valLen := int(binary.BigEndian.Uint16(hdr[idx : idx+2]))
	idx += 2
	if idx+valLen > len(hdr) {
		return 0, "", false
	}
	if asString {
		return idx + valLen, string(hdr[idx : idx+valLen]), true
	}
	return idx + valLen, "", true
}

// bedrockStreamEvent captures relevant ConverseStream event JSON fields.
type bedrockStreamEvent struct {
	ContentBlockIndex int `json:"contentBlockIndex"`
	Start             *struct {
		ToolUse *struct {
			ToolUseID string `json:"toolUseId"`
			Name      string `json:"name"`
		} `json:"toolUse"`
	} `json:"start"`
	Delta *struct {
		Text             string `json:"text"`
		ReasoningContent *struct {
			Text string `json:"text"`
		} `json:"reasoningContent"`
		ToolUse *struct {
			Input string `json:"input"`
		} `json:"toolUse"`
	} `json:"delta"`
	Usage *struct {
		InputTokens  int `json:"inputTokens"`
		OutputTokens int `json:"outputTokens"`
	} `json:"usage"`
}

// handleEventPayload decodes one ConverseStream JSON payload and applies text, reasoning, tool, or usage updates.
func (a *bedrockAccumulator) handleEventPayload(_ string, payload []byte) error {
	if len(bytes.TrimSpace(payload)) == 0 {
		return nil
	}
	var ev bedrockStreamEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return fmt.Errorf("decode bedrock stream event: %w", err)
	}
	if ev.Start != nil && ev.Start.ToolUse != nil {
		a.blocks[ev.ContentBlockIndex] = &ToolCall{ID: ev.Start.ToolUse.ToolUseID, Name: ev.Start.ToolUse.Name}
		a.order = append(a.order, ev.ContentBlockIndex)
	}
	if ev.Delta != nil {
		a.applyStreamDelta(ev.ContentBlockIndex, ev.Delta)
	}
	if ev.Usage != nil {
		a.usage = Usage{InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens}
	}
	return nil
}

// applyStreamDelta routes one ConverseStream delta to text, reasoning, or tool input JSON accumulation.
func (a *bedrockAccumulator) applyStreamDelta(idx int, delta *struct {
	Text             string `json:"text"`
	ReasoningContent *struct {
		Text string `json:"text"`
	} `json:"reasoningContent"`
	ToolUse *struct {
		Input string `json:"input"`
	} `json:"toolUse"`
}) {
	if delta.Text != "" {
		a.text.WriteString(delta.Text)
		emitEvent(a.emit, "text.delta", map[string]any{"text": delta.Text})
	}
	if delta.ReasoningContent != nil && delta.ReasoningContent.Text != "" {
		a.reasoning.WriteString(delta.ReasoningContent.Text)
		emitEvent(a.emit, "reasoning.delta", map[string]any{"text": delta.ReasoningContent.Text})
	}
	if delta.ToolUse != nil && delta.ToolUse.Input != "" {
		if tc, ok := a.blocks[idx]; ok {
			tc.RawArgs += delta.ToolUse.Input
		}
	}
}

// result finalizes accumulated tool call arguments into a StreamResult.
func (a *bedrockAccumulator) result() StreamResult {
	calls := make([]ToolCall, 0, len(a.order))
	for _, idx := range a.order {
		tc := a.blocks[idx]
		tc.Arguments = decodeToolArgs(tc.RawArgs)
		calls = append(calls, *tc)
	}
	return StreamResult{Text: a.text.String(), Reasoning: a.reasoning.String(), ToolCalls: calls, Usage: a.usage}
}

// bedrockJSONResponse models a non-streaming Converse API response.
type bedrockJSONResponse struct {
	Output struct {
		Message struct {
			Content []struct {
				Text             string `json:"text"`
				ReasoningContent *struct {
					ReasoningText *struct {
						Text string `json:"text"`
					} `json:"reasoningText"`
				} `json:"reasoningContent"`
				ToolUse *struct {
					ToolUseID string         `json:"toolUseId"`
					Name      string         `json:"name"`
					Input     map[string]any `json:"input"`
				} `json:"toolUse"`
			} `json:"content"`
		} `json:"message"`
	} `json:"output"`
	Usage struct {
		InputTokens  int `json:"inputTokens"`
		OutputTokens int `json:"outputTokens"`
	} `json:"usage"`
}

// decodeBedrockJSON parses a non-streaming Bedrock Converse JSON body into StreamResult.
func decodeBedrockJSON(r io.Reader) (StreamResult, error) {
	var parsed bedrockJSONResponse
	if err := json.NewDecoder(r).Decode(&parsed); err != nil {
		return StreamResult{}, fmt.Errorf("decode bedrock JSON response: %w", err)
	}
	var res StreamResult
	res.Usage = Usage{InputTokens: parsed.Usage.InputTokens, OutputTokens: parsed.Usage.OutputTokens}
	for _, blk := range parsed.Output.Message.Content {
		if blk.Text != "" {
			res.Text += blk.Text
		}
		if blk.ReasoningContent != nil && blk.ReasoningContent.ReasoningText != nil {
			res.Reasoning += blk.ReasoningContent.ReasoningText.Text
		}
		if blk.ToolUse != nil {
			args := blk.ToolUse.Input
			if args == nil {
				args = map[string]any{}
			}
			res.ToolCalls = append(res.ToolCalls, ToolCall{ID: blk.ToolUse.ToolUseID, Name: blk.ToolUse.Name, Arguments: args})
		}
	}
	return res, nil
}
