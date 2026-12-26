package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
)

// DubiasTestSample summarizes one challenge reply for a Dubias model test.
type DubiasTestSample struct {
	Index         int    `json:"index"`
	State         string `json:"state"`
	Count         int    `json:"count"`
	ExpectedCount int    `json:"expected_count"`
	Error         string `json:"error,omitempty"`
}

// DubiasTestResult is the model identity verdict returned by Dubias.
type DubiasTestResult struct {
	RequestedModel    string                 `json:"requested_model"`
	Decision          string                 `json:"decision"`
	Prediction        string                 `json:"prediction"`
	PredictionName    string                 `json:"prediction_name"`
	Family            string                 `json:"family_prediction"`
	FamilyName        string                 `json:"family_prediction_name"`
	Probability       *float64               `json:"probability,omitempty"`
	ProbabilityStatus string                 `json:"probability_status"`
	UsedOutputs       int                    `json:"used_outputs"`
	Results           []lmfpd.AnalysisResult `json:"results"`
	Evidence          lmfpd.Evidence         `json:"evidence"`
	Samples           []DubiasTestSample     `json:"samples"`
}

const dubiasTestTimeout = 150 * time.Second

var (
	dubiasDetectorMu    sync.Mutex
	dubiasDetectorCache *lmfpd.Detector
)

func loadDubiasDetector(ctx context.Context) (*lmfpd.Detector, error) {
	dubiasDetectorMu.Lock()
	defer dubiasDetectorMu.Unlock()
	if dubiasDetectorCache != nil {
		return dubiasDetectorCache, nil
	}
	cachePath := strings.TrimSpace(os.Getenv("SUB2API_LMFPD_CACHE"))
	if cachePath == "" {
		if st, err := os.Stat("/app/data"); err == nil && st.IsDir() {
			cachePath = "/app/data/lmfpd/data.bin"
		}
	}
	detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{
		Cache: cachePath,
		Sources: []string{
			"https://cdn.jsdmirror.com/npm/lmfpd-data@latest/",
			"https://lm.ikale.io/data/",
		},
	})
	if err != nil {
		return nil, err
	}
	dubiasDetectorCache = detector
	return detector, nil
}

// DubiasTest sends Dubias fingerprint challenges to the account's model,
// then scores the replies and returns the identified model name.
func (s *AccountTestService) DubiasTest(ctx context.Context, accountID int64, modelID string) (*DubiasTestResult, error) {
	return s.dubiasTest(ctx, accountID, modelID, false)
}

func (s *AccountTestService) dubiasTest(ctx context.Context, accountID int64, modelID string, automatic bool) (*DubiasTestResult, error) {
	if s == nil || s.accountRepo == nil {
		return nil, infraerrors.New(http.StatusServiceUnavailable, "DUBIAS_TEST_UNAVAILABLE", "账号测试服务不可用")
	}
	account, err := s.accountRepo.GetByID(ctx, accountID)
	if err != nil {
		return nil, infraerrors.New(http.StatusNotFound, "DUBIAS_TEST_ACCOUNT_NOT_FOUND", "账号不存在")
	}
	if account.IsSyntheticUITest() {
		return nil, infraerrors.New(http.StatusBadRequest, "DUBIAS_TEST_UNSUPPORTED_PLATFORM", "Dubias 测试不支持合成测试账号")
	}
	if !account.IsOpenAI() {
		return nil, infraerrors.New(http.StatusBadRequest, "DUBIAS_TEST_UNSUPPORTED_PLATFORM", "Dubias 模型测试当前仅支持 OpenAI 账号")
	}

	testModelID := strings.TrimSpace(modelID)
	if testModelID == "" {
		testModelID = openai.DefaultTestModel
	}

	challenges, err := lmfpd.GenerateChallenges(3)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "DUBIAS_TEST_INIT_FAILED", "生成 Dubias 测试内容失败：%v", err)
	}

	testCtx, cancel := context.WithTimeout(ctx, dubiasTestTimeout)
	defer cancel()

	detector, err := loadDubiasDetector(testCtx)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusBadGateway, "DUBIAS_TEST_DATA_LOAD_FAILED", "加载 Dubias 参考数据失败：%v", err)
	}

	outputs := make([]lmfpd.Output, len(challenges))
	samples := make([]DubiasTestSample, len(challenges))
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	failedCount := 0

	for i, challenge := range challenges {
		wg.Add(1)
		go func(i int, challenge lmfpd.Challenge) {
			defer wg.Done()
			text, callErr := s.sendOpenAIDubiasPrompt(testCtx, account, testModelID, challenge.Prompt, automatic)
			outputs[i] = lmfpd.Output{Text: text, ExpectedCount: challenge.ExpectedCount}
			sample := DubiasTestSample{
				Index:         i,
				ExpectedCount: challenge.ExpectedCount,
				Count:         len(lmfpd.ParseNumbers(text)),
			}
			if callErr != nil {
				sample.State = "failed"
				sample.Error = callErr.Error()
				errMu.Lock()
				failedCount++
				if firstErr == nil {
					firstErr = callErr
				}
				errMu.Unlock()
			} else if strings.TrimSpace(text) == "" {
				sample.State = "failed"
				sample.Error = "模型返回为空"
				errMu.Lock()
				failedCount++
				if firstErr == nil {
					firstErr = errors.New("模型返回为空")
				}
				errMu.Unlock()
			} else {
				sample.State = "complete"
			}
			samples[i] = sample
		}(i, challenge)
	}
	wg.Wait()

	if failedCount == len(challenges) {
		return nil, infraerrors.Newf(http.StatusBadGateway, "DUBIAS_TEST_UPSTREAM_FAILED", "Dubias 测试请求失败：%v", firstErr)
	}

	analysis, err := detector.Analyze(outputs, false)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "DUBIAS_TEST_ANALYZE_FAILED", "Dubias 评分失败：%v", err)
	}

	return &DubiasTestResult{
		RequestedModel:    testModelID,
		Decision:          analysis.Decision,
		Prediction:        analysis.Prediction,
		PredictionName:    analysis.PredictionName,
		Family:            analysis.FamilyPrediction,
		FamilyName:        analysis.FamilyPredictionName,
		Probability:       analysis.Probability,
		ProbabilityStatus: analysis.ProbabilityStatus,
		UsedOutputs:       analysis.UsedOutputs,
		Results:           analysis.Results,
		Evidence:          analysis.Evidence,
		Samples:           samples,
	}, nil
}

func (s *AccountTestService) sendOpenAIDubiasPrompt(ctx context.Context, account *Account, modelID, prompt string, automatic bool) (string, error) {
	credentialAccount := account
	if account.IsCredentialShadow() {
		resolved, err := resolveCredentialAccount(ctx, s.accountRepo, account)
		if err != nil {
			return "", err
		}
		credentialAccount = resolved
	}

	testModelID := strings.TrimSpace(modelID)
	if testModelID == "" {
		testModelID = openai.DefaultTestModel
	}
	if !automatic {
		testModelID = account.GetMappedModel(testModelID)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	if credentialAccount.IsOAuth() {
		authToken := credentialAccount.GetOpenAIAccessToken()
		if authToken == "" && !credentialAccount.IsOpenAIAgentIdentity() {
			return "", errors.New("No access token available")
		}
		upstreamModel := normalizeOpenAIModelForUpstream(credentialAccount, testModelID)
		payload := createOpenAIDubiasResponsesPayload(upstreamModel, prompt, true, false)
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatgptCodexAPIURL, bytes.NewReader(payloadBytes))
		if err != nil {
			return "", err
		}
		req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Header.Set("Content-Type", "application/json")
		if credentialAccount.IsOpenAIAgentIdentity() {
			authHeaders, authErr := buildAgentIdentityAuthenticationHeaders(ctx, s.accountRepo, s.agentIdentityWS, &s.agentIdentityTaskMu, credentialAccount)
			if authErr != nil {
				return "", errors.New("Failed to build Agent Identity authentication")
			}
			for key, values := range authHeaders {
				for _, value := range values {
					req.Header.Add(key, value)
				}
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+authToken)
		}
		req.Host = "chatgpt.com"
		req.Header.Set("accept", "text/event-stream")
		req.Header.Set("OpenAI-Beta", "responses=experimental")
		canonical := resolveCodexOutboundIdentity("")
		req.Header.Set("Originator", canonical.originator)
		if customUA := strings.TrimSpace(credentialAccount.GetOpenAIUserAgent()); customUA != "" {
			req.Header.Set("User-Agent", customUA)
		} else {
			req.Header.Set("User-Agent", canonical.userAgent)
		}
		setOpenAIChatGPTAccountHeaders(req.Header, credentialAccount)
		enforceCodexIdentityHeadersWithUA(req.Header, credentialAccount.GetOpenAIUserAgent())
		credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		req = markOpenAIHTTPRelay(req, account, true)

		resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, true)
		if err != nil {
			return "", fmt.Errorf("request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			if !automatic && resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
				_ = s.accountRepo.SetError(ctx, account.ID, fmt.Sprintf("Dubias test authentication failed (401): %s", string(body)))
			}
			return "", fmt.Errorf("API returned %d: %s", resp.StatusCode, truncateDubiasError(string(body)))
		}
		if automatic {
			if updates, err := extractOpenAICodexProbeUpdates(resp); err == nil && len(updates) > 0 {
				if err := s.accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
					log.Printf("[QuotaMonitor] quota update failed account=%d", account.ID)
				}
			}
		}
		return collectOpenAIResponsesText(resp.Body)
	}

	if credentialAccount.Type == "apikey" {
		authToken := credentialAccount.GetOpenAIProtocolAPIKey()
		if authToken == "" {
			return "", errors.New("No API key available")
		}
		baseURL := credentialAccount.GetOpenAIBaseURL()
		if baseURL == "" {
			baseURL = "https://api.openai.com"
		}
		normalizedBaseURL, err := s.validateUpstreamBaseURL(baseURL)
		if err != nil {
			return "", fmt.Errorf("invalid base URL: %w", err)
		}
		if !openai_compat.ShouldUseResponsesAPI(account.Extra) {
			return s.sendOpenAIDubiasChatCompletions(ctx, account, testModelID, prompt, normalizedBaseURL, authToken, automatic)
		}
		apiURL := buildOpenAIResponsesURLForPlatform(credentialAccount.Platform, normalizedBaseURL)
		officialAPIKey := credentialAccount.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(apiURL)
		payload := createOpenAIDubiasResponsesPayload(testModelID, prompt, false, officialAPIKey)
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
		if err != nil {
			return "", err
		}
		req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		req.Header.Set("Content-Type", "application/json")
		if !officialAPIKey {
			applyOpenAICodexProbeHeaders(req.Header)
		}
		req.Header.Set("Authorization", "Bearer "+authToken)
		credentialAccount.ApplyHeaderOverrides(req.Context(), req.Header)
		if !officialAPIKey {
			req = markOpenAIHTTPRelay(req, account, true)
		}
		resp, err := s.doOpenAIAccountTestUpstream(req, proxyURL, account, true)
		if err != nil {
			return "", fmt.Errorf("request failed: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return "", fmt.Errorf("API returned %d: %s", resp.StatusCode, truncateDubiasError(string(body)))
		}
		return collectOpenAIResponsesText(resp.Body)
	}

	return "", fmt.Errorf("unsupported account type: %s", credentialAccount.Type)
}

func (s *AccountTestService) sendOpenAIDubiasChatCompletions(
	ctx context.Context,
	account *Account,
	testModelID, prompt, normalizedBaseURL, authToken string,
	automatic bool,
) (string, error) {
	apiURL := buildOpenAIChatCompletionsURL(normalizedBaseURL)
	payload := createOpenAIChatCompletionsTestPayload(testModelID, prompt)
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(payloadBytes))
	if err != nil {
		return "", err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+authToken)
	applyOpenCodeUpstreamUserAgent(account, apiURL, req.Header)
	account.ApplyHeaderOverrides(req.Context(), req.Header)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.DoWithTLS(req, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
	if err != nil {
		return "", fmt.Errorf("Chat Completions request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if !automatic && resp.StatusCode == http.StatusUnauthorized && s.accountRepo != nil {
			_ = s.accountRepo.SetError(ctx, account.ID, fmt.Sprintf("Dubias test authentication failed (401): %s", string(body)))
		}
		return "", fmt.Errorf("Chat Completions API returned %d: %s", resp.StatusCode, truncateDubiasError(string(body)))
	}
	return collectOpenAIChatCompletionsText(resp.Body)
}

func createOpenAIDubiasResponsesPayload(modelID, prompt string, isOAuth, officialAPIKey bool) map[string]any {
	payload := map[string]any{
		"model": modelID,
		"input": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{
						"type": "input_text",
						"text": prompt,
					},
				},
			},
		},
		"stream": true,
	}
	if isOAuth {
		payload["store"] = false
		payload["instructions"] = "You are a helpful assistant."
	} else if !officialAPIKey {
		payload["instructions"] = openai.DefaultInstructions
	}
	return payload
}

func collectOpenAIResponsesText(body io.Reader) (string, error) {
	reader := bufio.NewReader(body)
	var out strings.Builder
	seenJSON := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				if out.Len() > 0 {
					return out.String(), nil
				}
				if seenJSON {
					return "", errors.New("stream ended before response.completed")
				}
				return "", errors.New("empty response stream")
			}
			return "", fmt.Errorf("stream read error: %w", err)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !sseDataPrefix.MatchString(line) {
			// Some compatible endpoints ignore stream=true and return plain JSON.
			if strings.HasPrefix(line, "{") {
				var data map[string]any
				if json.Unmarshal([]byte(line), &data) == nil {
					if text := extractDubiasResponsesText(data); text != "" {
						return text, nil
					}
					if err := openAIErrorFromMap(data); err != nil {
						return "", err
					}
				}
			}
			continue
		}
		seenJSON = true
		jsonStr := sseDataPrefix.ReplaceAllString(line, "")
		if jsonStr == "[DONE]" {
			if out.Len() > 0 {
				return out.String(), nil
			}
			return "", errors.New("stream ended before response.completed")
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			continue
		}
		switch data["type"] {
		case "response.output_text.delta":
			if delta, ok := data["delta"].(string); ok && delta != "" {
				out.WriteString(delta)
			}
		case "response.output_text.done":
			if out.Len() == 0 {
				if text, ok := data["text"].(string); ok && text != "" {
					out.WriteString(text)
				}
			}
		case "response.completed", "response.done":
			if out.Len() == 0 {
				if text := extractDubiasResponsesText(data["response"]); text != "" {
					out.WriteString(text)
				}
			}
			return out.String(), nil
		case "response.failed":
			if err := openAIErrorFromResponse(data); err != nil {
				return "", err
			}
			return "", errors.New("OpenAI response failed")
		case "error":
			if err := openAIErrorFromMap(data); err != nil {
				return "", err
			}
			return "", errors.New("OpenAI response error")
		}
	}
}

func collectOpenAIChatCompletionsText(body io.Reader) (string, error) {
	reader := bufio.NewReader(body)
	var out strings.Builder
	seenFinish := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				if out.Len() > 0 || seenFinish {
					return out.String(), nil
				}
				return "", errors.New("Chat Completions stream ended before [DONE]")
			}
			return "", fmt.Errorf("Chat Completions stream read error: %w", err)
		}
		line = strings.TrimSpace(line)
		if line == "" || !sseDataPrefix.MatchString(line) {
			continue
		}
		jsonStr := sseDataPrefix.ReplaceAllString(line, "")
		if jsonStr == "[DONE]" {
			return out.String(), nil
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(jsonStr), &data); err != nil {
			return "", errors.New("invalid Chat Completions response: expected JSON data")
		}
		if err := openAIErrorFromMap(data); err != nil {
			return "", err
		}
		if choices, ok := data["choices"].([]any); ok {
			for _, choiceValue := range choices {
				choice, ok := choiceValue.(map[string]any)
				if !ok {
					continue
				}
				if delta, ok := choice["delta"].(map[string]any); ok {
					if text, ok := delta["content"].(string); ok && text != "" {
						out.WriteString(text)
					}
				}
				if message, ok := choice["message"].(map[string]any); ok {
					if text, ok := message["content"].(string); ok && text != "" {
						out.WriteString(text)
					}
				}
				if finishReason, ok := choice["finish_reason"].(string); ok && finishReason != "" {
					seenFinish = true
				}
			}
		}
	}
}

func extractDubiasResponsesText(raw any) string {
	data, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	var out strings.Builder
	if output, ok := data["output"].([]any); ok {
		for _, itemValue := range output {
			item, ok := itemValue.(map[string]any)
			if !ok || item["type"] != "message" {
				continue
			}
			if content, ok := item["content"].([]any); ok {
				for _, partValue := range content {
					part, ok := partValue.(map[string]any)
					if !ok || part["type"] != "output_text" {
						continue
					}
					if text, ok := part["text"].(string); ok {
						out.WriteString(text)
					}
				}
			}
		}
	}
	if out.Len() > 0 {
		return out.String()
	}
	if text, ok := data["output_text"].(string); ok {
		return text
	}
	return ""
}

func openAIErrorFromResponse(data map[string]any) error {
	response, ok := data["response"].(map[string]any)
	if !ok {
		return errors.New("OpenAI response failed")
	}
	if errData, ok := response["error"].(map[string]any); ok {
		if msg, ok := errData["message"].(string); ok && msg != "" {
			return errors.New(msg)
		}
	}
	return errors.New("OpenAI response failed")
}

func openAIErrorFromMap(data map[string]any) error {
	errData, ok := data["error"].(map[string]any)
	if !ok {
		return nil
	}
	if msg, ok := errData["message"].(string); ok && msg != "" {
		return errors.New(msg)
	}
	return errors.New("OpenAI response error")
}

func truncateDubiasError(message string) string {
	message = strings.TrimSpace(message)
	if len(message) > 500 {
		return message[:500] + "..."
	}
	return message
}
