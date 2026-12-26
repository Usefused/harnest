// File wave12c_test.go verifies Bedrock IRSA web-identity exchange, EC2 IMDSv2 resolution, and tool-level cachePoint markers.
package llm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestBedrockIRSAAndIMDSv2Credentials verifies STS AssumeRoleWithWebIdentity and IMDSv2 credential flows.
func TestBedrockIRSAAndIMDSv2Credentials(t *testing.T) {
	assertBedrockIRSA(t)
	assertBedrockIMDSv2(t)
}

// assertBedrockIRSA exercises STS AssumeRoleWithWebIdentity XML decoding via AWS_STS_ENDPOINT.
func assertBedrockIRSA(t *testing.T) {
	t.Helper()
	tokPath := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokPath, []byte("jwt-token-value"), 0o600)
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>AKIRSA</AccessKeyId><SecretAccessKey>SKIRSA</SecretAccessKey><SessionToken>STIRSA</SessionToken></Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`))
	}))
	defer sts.Close()
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokPath)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123:role/test")
	t.Setenv("AWS_STS_ENDPOINT", sts.URL)
	creds, ok := resolveAWSCredentialsFromIRSA(context.Background(), ModelConfig{BedrockRegion: "us-east-1"}, sts.Client())
	if !ok || creds.AccessKeyID != "AKIRSA" || creds.SessionToken != "STIRSA" {
		t.Fatalf("unexpected IRSA credentials: %+v ok=%v", creds, ok)
	}
}

// assertBedrockIMDSv2 exercises token, role lookup, and credential decoding via AWS_EC2_METADATA_HOST.
func assertBedrockIMDSv2(t *testing.T) {
	t.Helper()
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest/api/token":
			_, _ = w.Write([]byte("tok-imds-1"))
		case "/latest/meta-data/iam/security-credentials/":
			_, _ = w.Write([]byte("my-ec2-role"))
		case "/latest/meta-data/iam/security-credentials/my-ec2-role":
			_, _ = w.Write([]byte(`{"AccessKeyId":"AKIMDS","SecretAccessKey":"SKIMDS","Token":"STIMDS"}`))
		}
	}))
	defer imds.Close()
	t.Setenv("AWS_EC2_METADATA_HOST", imds.URL)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "")
	creds, ok := resolveAWSCredentialsFromIMDSv2(context.Background(), imds.Client())
	if !ok || creds.AccessKeyID != "AKIMDS" || creds.SessionToken != "STIMDS" {
		t.Fatalf("unexpected IMDSv2 credentials: %+v ok=%v", creds, ok)
	}
}

// TestBedrockToolCachePoint verifies tool-level cachePoint is appended when PromptCache is enabled.
func TestBedrockToolCachePoint(t *testing.T) {
	payload := buildBedrockPayload(StreamRequest{
		Model:        ModelConfig{PromptCache: true},
		Instructions: "system prompt",
		Tools:        []contract.ToolSchema{{Name: "lookup", Description: "d"}},
	})
	toolCfg, ok := payload["toolConfig"].(map[string]any)
	if !ok {
		t.Fatalf("expected toolConfig map, got %+v", payload)
	}
	tools, ok := toolCfg["tools"].([]map[string]any)
	if !ok || len(tools) != 2 || tools[1]["cachePoint"] == nil {
		t.Fatalf("expected trailing tool cachePoint, got %+v", toolCfg["tools"])
	}
}
