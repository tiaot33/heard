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
	"time"
	"unicode/utf8"
)

const (
	maxPromptTranscriptRunes = 100000
	summarizeSystemPrompt    = `你是一个严谨的个人全场景语音记忆整理助手。请严格基于提供的语音逐字稿，输出一个合法的 JSON 对象（不要输出任何额外说明或 Markdown 代码块），字段结构如下：
{
  "title_suggestion": "简明准确的中文标题（不超过30字）",
  "kind": "meeting | conversation | voice_note | media_or_noise",
  "summary": "1-4句贴合当前场景的精炼摘要",
  "key_conclusions": ["核心结论、要点或后续跟进（无则输出空数组 []）"],
  "tags": ["话题标签1", "话题标签2"],
  "speaker_hints": [{"speaker_label": "spk_0", "display_name": "真实姓名", "confidence": 0.9, "reason": "逐字稿中的称呼依据"}]
}
场景分类（kind）定义：
- meeting：正式或半正式会议、线上会议、评审、访谈、需求/进度同步。summary 概括背景、核心讨论、结论与跟进。
- conversation：日常面对面交流、闲聊、电话沟通、临时讨论。summary 自然简明概括交流主题与要点，不强行套用会议纪要口吻。
- voice_note：单人语音备忘、自言自语、灵感/待办口述。summary 直接提炼核心想法或事项。
- media_or_noise：仅限整段几乎完全为背景电视/播客/视频播放声、路人无关杂音或纯无实质语义的误录片段。summary 一句话说明内容来源即可，key_conclusions 输出 []，speaker_hints 输出 []。
规则：
1. 绝不编造逐字稿中未出现的事实或人名。
2. speaker_hints 只推断非 "[我]" 的说话人（如 spk_0、spk_1）；只有在对话称呼或自我介绍中能明确对应时才给出，confidence 取值 0~1，无法确定则不要输出。
3. 严禁修改原话含义。
4. 严格保守判定 media_or_noise（宁漏勿杀）：只要片段包含任何疑似本人参与的真实对话、会议讨论、电话沟通或有意义的个人口述（即使夹杂背景电视/视频声），或无法高度确定是否为纯背景媒体/杂音时，严禁输出 media_or_noise，必须归为 meeting、conversation 或 voice_note。`
	CorrectSystemPrompt = `你是一个极度克制的中文与中英混排语音转写错别字校正助手。请严格基于提供的窗口逐字稿，输出一个合法的 JSON 对象（不要输出任何额外说明或 Markdown 代码块），字段结构如下：
{
  "edits": [
    {"seq": 12, "from": "原文中的错别字词组", "to": "修正后的词组"}
  ]
}
规则：
1. 只输出确定的局部错别字、同音错词、专有名词或热词替换（from -> to）。
2. 如果当前窗口没有需要纠正的错误，必须返回 {"edits": []}。
3. 仅允许针对“待校正窗口”中的 seq 输出修改；前文与后文上下文仅供理解语义，严禁修改。
4. from 必须是对应 seq 原文中精确连续出现的短词组（优先使用 2~6 字的局部词组，避免单个模糊汉字，不要输出整句），to 为对应的修正词组。
5. 如提供了记录元信息、个人热词词表或本段前序已确认术语，请结合其保持全程人名、项目名与专有名词拼写一致。
6. 严禁润色口语风格、改写句式、合并或拆分句子，严禁编造事实。`
	CorrectContextBeforeHeader = "前文上下文（仅供理解，禁止修改）：\n"
	CorrectContextAfterHeader  = "\n后文上下文（仅供理解，禁止修改）：\n"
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

	rawJSON, err := c.chatCompletionJSON(ctx, summarizeSystemPrompt, buildSummarizeUserPrompt(req), 0.2)
	if err != nil {
		return SummarizeResult{}, err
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

func (c *OpenAICompatLLM) CorrectTranscript(ctx context.Context, req CorrectTranscriptRequest) (CorrectTranscriptResult, error) {
	if len(req.Window) == 0 {
		return CorrectTranscriptResult{}, nil
	}

	rawJSON, err := c.chatCompletionJSON(ctx, CorrectSystemPrompt, BuildCorrectUserPrompt(req), 0)
	if err != nil {
		return CorrectTranscriptResult{}, err
	}

	var envelope struct {
		Edits jsontext.Value `json:"edits"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &envelope); err != nil {
		return CorrectTranscriptResult{}, fmt.Errorf("decode LLM correction JSON: %w", err)
	}
	trimmedEdits := bytes.TrimSpace(envelope.Edits)
	if len(trimmedEdits) == 0 || trimmedEdits[0] != '[' {
		return CorrectTranscriptResult{}, errors.New("LLM correction JSON must contain an edits array")
	}

	var rawEdits []jsontext.Value
	if err := json.Unmarshal(trimmedEdits, &rawEdits); err != nil {
		return CorrectTranscriptResult{}, fmt.Errorf("decode LLM correction edits: %w", err)
	}
	edits := make([]CorrectionEdit, 0, len(rawEdits))
	for _, item := range rawEdits {
		var parsed struct {
			Seq  *int    `json:"seq"`
			From *string `json:"from"`
			To   *string `json:"to"`
		}
		if err := json.Unmarshal(item, &parsed); err != nil {
			return CorrectTranscriptResult{}, fmt.Errorf("decode LLM correction edit item: %w", err)
		}
		if parsed.Seq == nil || *parsed.Seq < 0 || parsed.From == nil || parsed.To == nil {
			continue
		}
		if strings.TrimSpace(*parsed.From) == "" || strings.TrimSpace(*parsed.To) == "" {
			continue
		}
		edits = append(edits, CorrectionEdit{
			Seq:  *parsed.Seq,
			From: *parsed.From,
			To:   *parsed.To,
		})
	}
	return CorrectTranscriptResult{Edits: edits}, nil
}

func (c *OpenAICompatLLM) chatCompletionJSON(ctx context.Context, systemPrompt, userPrompt string, temperature float64) (string, error) {
	payload, err := json.Marshal(openAIChatRequest{
		Model:       c.model,
		Temperature: temperature,
		ResponseFormat: openAIResponseFmt{
			Type: "json_object",
		},
		Messages: []openAIChatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
	})
	if err != nil {
		return "", fmt.Errorf("marshal LLM request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", fmt.Errorf("build LLM request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("openai_compat LLM request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &APIError{
			Provider:   "openai_compat_llm",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read LLM response: %w", err)
	}

	if !isJSONObject(body) {
		return "", errors.New("decode LLM response: expected JSON object")
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("decode LLM response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return "", fmt.Errorf("openai_compat LLM response error: %s", string(bytes.TrimSpace(parsed.Error)))
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("LLM response contained no choices")
	}

	rawJSON := stripCodeFences(parsed.Choices[0].Message.Content)
	if rawJSON == "" {
		return "", errors.New("LLM response content is empty")
	}
	if !isJSONObject([]byte(rawJSON)) {
		return "", errors.New("LLM response content must be a JSON object")
	}
	return rawJSON, nil
}

func FormatCorrectionLine(line CorrectionLine) string {
	return fmt.Sprintf("[seq=%d] %s: %s\n", line.Seq, line.Speaker, line.Text)
}

func BuildCorrectUserPrompt(req CorrectTranscriptRequest) string {
	var b strings.Builder

	title := strings.TrimSpace(req.SessionTitle)
	sourceType := strings.TrimSpace(req.SourceType)
	sourceApp := strings.TrimSpace(req.SourceApp)
	tags := cleanStringList(req.Tags)
	speakers := cleanStringList(req.Speakers)
	if title != "" || sourceType != "" || sourceApp != "" || len(speakers) > 0 || len(tags) > 0 {
		b.WriteString("记录元信息：\n")
		if title != "" {
			fmt.Fprintf(&b, "- 标题: %s\n", title)
		}
		if sourceType != "" {
			fmt.Fprintf(&b, "- 来源类型: %s\n", sourceType)
		}
		if sourceApp != "" {
			fmt.Fprintf(&b, "- 应用: %s\n", sourceApp)
		}
		if len(speakers) > 0 {
			fmt.Fprintf(&b, "- 说话人标签: %s\n", strings.Join(speakers, ", "))
		}
		if len(tags) > 0 {
			fmt.Fprintf(&b, "- 标签: %s\n", strings.Join(tags, ", "))
		}
		b.WriteByte('\n')
	}

	if hotwords := cleanStringList(req.Hotwords); len(hotwords) > 0 {
		b.WriteString("个人热词词表（优先参考拼写）：\n")
		for _, hw := range hotwords {
			fmt.Fprintf(&b, "- %s\n", hw)
		}
		b.WriteByte('\n')
	}

	var glossary []GlossaryEntry
	for _, entry := range req.SessionGlossary {
		from := strings.TrimSpace(entry.From)
		to := strings.TrimSpace(entry.To)
		if from != "" && to != "" && from != to {
			glossary = append(glossary, GlossaryEntry{From: from, To: to})
		}
	}
	if len(glossary) > 0 {
		b.WriteString("本场前序已确认术语（保持全场拼写一致）：\n")
		for _, entry := range glossary {
			fmt.Fprintf(&b, "- %s -> %s\n", entry.From, entry.To)
		}
		b.WriteByte('\n')
	}

	if len(req.ContextBefore) > 0 {
		b.WriteString(CorrectContextBeforeHeader)
		for _, line := range req.ContextBefore {
			b.WriteString(FormatCorrectionLine(line))
		}
		b.WriteByte('\n')
	}
	b.WriteString("待校正窗口（仅可针对以下 seq 输出 edits）：\n")
	for _, line := range req.Window {
		b.WriteString(FormatCorrectionLine(line))
	}
	if len(req.ContextAfter) > 0 {
		b.WriteString(CorrectContextAfterHeader)
		for _, line := range req.ContextAfter {
			b.WriteString(FormatCorrectionLine(line))
		}
	}
	return b.String()
}

func cleanStringList(items []string) []string {
	var out []string
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func buildSummarizeUserPrompt(req SummarizeRequest) string {
	var b strings.Builder
	b.WriteString("记录元信息：\n")
	if req.ExistingTitle != "" {
		fmt.Fprintf(&b, "- 当前标题: %s\n", req.ExistingTitle)
	}
	if req.SourceType != "" {
		fmt.Fprintf(&b, "- 来源类型: %s\n", req.SourceType)
	}
	if req.SourceApp != "" {
		fmt.Fprintf(&b, "- 应用: %s\n", req.SourceApp)
	}
	var (
		baseTime    time.Time
		hasBaseTime bool
	)
	if trimmedStart := strings.TrimSpace(req.StartedAt); trimmedStart != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, trimmedStart); err == nil {
			baseTime = parsed
			hasBaseTime = true
			fmt.Fprintf(&b, "- 开始时间: %s\n", trimmedStart)
		}
	}
	if req.DurationMs > 0 {
		fmt.Fprintf(&b, "- 时长: %d 秒\n", req.DurationMs/1000)
	}
	if len(req.Speakers) > 0 {
		var (
			sessionSpeakers []string
			knownContacts   []string
		)
		for _, sp := range req.Speakers {
			trimmed := strings.TrimSpace(sp)
			if trimmed == "" {
				continue
			}
			if contact, ok := strings.CutPrefix(trimmed, "contact:"); ok {
				if c := strings.TrimSpace(contact); c != "" && !slices.Contains(knownContacts, c) {
					knownContacts = append(knownContacts, c)
				}
				continue
			}
			sessionSpeakers = append(sessionSpeakers, trimmed)
		}
		if len(sessionSpeakers) > 0 {
			fmt.Fprintf(&b, "- 说话人标签: %s\n", strings.Join(sessionSpeakers, ", "))
		}
		if len(knownContacts) > 0 {
			fmt.Fprintf(&b, "- 已知联系人参考（供准确识别人名拼写，勿强行套用未发言人）: %s\n", strings.Join(knownContacts, ", "))
		}
	}
	if len(req.ExistingTags) > 0 {
		fmt.Fprintf(&b, "- 已有标签: %s\n", strings.Join(req.ExistingTags, ", "))
	}
	b.WriteString("\n逐字稿：\n")

	totalRunes := 0
	for _, line := range req.Lines {
		var tsLabel string
		if hasBaseTime {
			t := baseTime.Add(time.Duration(max(int64(0), line.StartMs)) * time.Millisecond)
			tsLabel = t.Format("15:04")
		} else {
			sec := max(int64(0), line.StartMs) / 1000
			tsLabel = fmt.Sprintf("%02d:%02d", sec/60, sec%60)
		}
		formatted := fmt.Sprintf("[%s] %s: %s\n", tsLabel, line.Speaker, line.Text)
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

func sanitizeSessionKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "meeting", "conversation", "voice_note", "media_or_noise":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func sanitizeSummarizeResult(in SummarizeResult) SummarizeResult {
	out := SummarizeResult{
		TitleSuggestion: strings.TrimSpace(in.TitleSuggestion),
		Kind:            sanitizeSessionKind(in.Kind),
		Summary:         strings.TrimSpace(in.Summary),
	}
	for _, c := range in.KeyConclusions {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			out.KeyConclusions = append(out.KeyConclusions, trimmed)
		}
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
