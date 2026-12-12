package provider

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	maxPromptTranscriptRunes = 100000
	summarizeSystemPrompt    = `你是一个严谨的个人会议语音记忆整理助手。请严格基于提供的会议逐字稿，输出一个合法的 JSON 对象（不要输出任何额外说明或 Markdown 代码块），字段结构如下：
{
  "title_suggestion": "简明准确的中文会议标题（不超过30字）",
  "summary": "2-4句精炼摘要，概括会议背景、核心讨论和结果",
  "key_conclusions": ["核心结论1", "核心结论2"],
  "action_items": [{"task": "具体待办事项", "owner": "负责人（未知留空）", "deadline": "截止时间（未知留空）"}],
  "tags": ["话题标签1", "话题标签2"],
  "speaker_hints": [{"speaker_label": "spk_0", "display_name": "真实姓名", "confidence": 0.9, "reason": "逐字稿中的称呼依据"}]
}
规则：
1. 绝不编造逐字稿中未出现的事实、人名或截止时间。
2. speaker_hints 只推断非 "[我]" 的远端说话人（如 spk_0、spk_1）；只有在对话称呼或自我介绍中能明确对应时才给出，confidence 取值 0~1，无法确定则不要输出。
3. 严禁修改原话含义。`
)

type OpenAICompatLLMConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	HTTPClient *http.Client
}

type OpenAICompatLLM struct {
	endpoint string
	apiKey   string
	model    string
	client   *http.Client
}

func NewOpenAICompatLLM(cfg OpenAICompatLLMConfig) (*OpenAICompatLLM, error) {
	endpointURL, err := buildEndpointURL(cfg.BaseURL, "/chat/completions")
	if err != nil {
		return nil, fmt.Errorf("openai_compat LLM %w", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openai_compat LLM API key is required")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("openai_compat LLM model is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultLLMTimeout}
	}
	return &OpenAICompatLLM{
		endpoint: endpointURL.String(),
		apiKey:   strings.TrimSpace(cfg.APIKey),
		model:    strings.TrimSpace(cfg.Model),
		client:   client,
	}, nil
}

type openAIChatRequest struct {
	Model          string              `json:"model"`
	Temperature    float64             `json:"temperature"`
	ResponseFormat openAIResponseFmt   `json:"response_format"`
	Messages       []openAIChatMessage `json:"messages"`
}

type openAIResponseFmt struct {
	Type string `json:"type"`
}

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIChatResponse struct {
	Error   jsontext.Value `json:"error"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (c *OpenAICompatLLM) Summarize(ctx context.Context, req SummarizeRequest) (SummarizeResult, error) {
	if len(req.Lines) == 0 {
		return SummarizeResult{}, nil
	}

	payload, err := json.Marshal(openAIChatRequest{
		Model:       c.model,
		Temperature: 0.2,
		ResponseFormat: openAIResponseFmt{
			Type: "json_object",
		},
		Messages: []openAIChatMessage{
			{Role: "system", Content: summarizeSystemPrompt},
			{Role: "user", Content: buildSummarizeUserPrompt(req)},
		},
	})
	if err != nil {
		return SummarizeResult{}, fmt.Errorf("marshal LLM request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return SummarizeResult{}, fmt.Errorf("build LLM request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return SummarizeResult{}, fmt.Errorf("openai_compat LLM request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SummarizeResult{}, &APIError{
			Provider:   "openai_compat_llm",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return SummarizeResult{}, fmt.Errorf("read LLM response: %w", err)
	}

	if !isJSONObject(body) {
		return SummarizeResult{}, errors.New("decode LLM response: expected JSON object")
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return SummarizeResult{}, fmt.Errorf("decode LLM response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return SummarizeResult{}, fmt.Errorf("openai_compat LLM response error: %s", string(bytes.TrimSpace(parsed.Error)))
	}
	if len(parsed.Choices) == 0 {
		return SummarizeResult{}, errors.New("LLM response contained no choices")
	}

	rawJSON := stripCodeFences(parsed.Choices[0].Message.Content)
	if rawJSON == "" {
		return SummarizeResult{}, errors.New("LLM response content is empty")
	}
	if !isJSONObject([]byte(rawJSON)) {
		return SummarizeResult{}, errors.New("LLM summary content must be a JSON object")
	}

	var result SummarizeResult
	if err := json.Unmarshal([]byte(rawJSON), &result); err != nil {
		return SummarizeResult{}, fmt.Errorf("decode LLM summary JSON: %w", err)
	}
	sanitized := sanitizeSummarizeResult(result)
	if sanitized.Summary == "" {
		return SummarizeResult{}, errors.New("LLM response missing non-empty summary")
	}
	return sanitized, nil
}

func buildSummarizeUserPrompt(req SummarizeRequest) string {
	var b strings.Builder
	b.WriteString("会议元信息：\n")
	if req.ExistingTitle != "" {
		fmt.Fprintf(&b, "- 当前标题: %s\n", req.ExistingTitle)
	}
	if req.SourceType != "" {
		fmt.Fprintf(&b, "- 来源类型: %s\n", req.SourceType)
	}
	if req.SourceApp != "" {
		fmt.Fprintf(&b, "- 会议软件: %s\n", req.SourceApp)
	}
	if req.DurationMs > 0 {
		fmt.Fprintf(&b, "- 时长: %d 秒\n", req.DurationMs/1000)
	}
	if len(req.Speakers) > 0 {
		fmt.Fprintf(&b, "- 说话人标签: %s\n", strings.Join(req.Speakers, ", "))
	}
	if len(req.ExistingTags) > 0 {
		fmt.Fprintf(&b, "- 已有标签: %s\n", strings.Join(req.ExistingTags, ", "))
	}
	b.WriteString("\n逐字稿：\n")

	totalRunes := 0
	for _, line := range req.Lines {
		sec := line.StartMs / 1000
		formatted := fmt.Sprintf("[%02d:%02d] %s: %s\n", sec/60, sec%60, line.Speaker, line.Text)
		lineRunes := utf8.RuneCountInString(formatted)
		if totalRunes+lineRunes > maxPromptTranscriptRunes {
			remain := maxPromptTranscriptRunes - totalRunes
			if remain > 0 {
				truncated := truncateRunes(formatted, remain)
				b.WriteString(truncated)
				if !strings.HasSuffix(truncated, "\n") {
					b.WriteByte('\n')
				}
			}
			b.WriteString("\n[... 后续逐字稿因长度限制已截断 ...]\n")
			break
		}
		b.WriteString(formatted)
		totalRunes += lineRunes
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func stripCodeFences(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	firstNL := strings.IndexByte(trimmed, '\n')
	if firstNL < 0 {
		return trimmed
	}
	rest := trimmed[firstNL+1:]
	if before, ok := strings.CutSuffix(strings.TrimSpace(rest), "```"); ok {
		return strings.TrimSpace(before)
	}
	return strings.TrimSpace(rest)
}

func sanitizeSummarizeResult(in SummarizeResult) SummarizeResult {
	out := SummarizeResult{
		TitleSuggestion: strings.TrimSpace(in.TitleSuggestion),
		Summary:         strings.TrimSpace(in.Summary),
	}
	for _, c := range in.KeyConclusions {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			out.KeyConclusions = append(out.KeyConclusions, trimmed)
		}
	}
	for _, item := range in.ActionItems {
		task := strings.TrimSpace(item.Task)
		if task == "" {
			continue
		}
		out.ActionItems = append(out.ActionItems, ActionItem{
			Task:     task,
			Owner:    strings.TrimSpace(item.Owner),
			Deadline: strings.TrimSpace(item.Deadline),
		})
	}
	for _, tag := range in.Tags {
		if trimmed := strings.TrimSpace(tag); trimmed != "" && !slices.Contains(out.Tags, trimmed) {
			out.Tags = append(out.Tags, trimmed)
		}
	}
	for _, h := range in.SpeakerHints {
		label := strings.TrimSpace(h.SpeakerLabel)
		name := strings.TrimSpace(h.DisplayName)
		if label == "" || name == "" || label == "[我]" {
			continue
		}
		out.SpeakerHints = append(out.SpeakerHints, SpeakerHint{
			SpeakerLabel: label,
			DisplayName:  name,
			Confidence:   clampConfidence(h.Confidence),
			Reason:       strings.TrimSpace(h.Reason),
		})
	}
	return out
}
