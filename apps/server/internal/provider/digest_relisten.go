package provider

import (
	"cmp"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	digestSystemPrompt = `你是一个严谨的个人语音记忆简报整理助手。请基于提供的某日或某周内所有已完成会话的摘要、关键结论、参与人和标签，生成一份精炼、结构化的中文复盘简报，输出合法 JSON 对象（不要输出任何额外说明或 Markdown 代码块）：
{
  "overview": "1-3句高度概括本周期的核心进展与主要脉络",
  "main_conclusions": [
    {"text": "主线结论或重要决策", "session_ids": ["对应真实session_id"]}
  ],
  "follow_ups": [
    {"text": "待跟进事项、行动项或口头承诺（注明责任人/时间如有）", "session_ids": ["对应真实session_id"]}
  ],
  "voice_notes": [
    {"text": "零散语音备忘(voice_note)提炼出的灵感、备忘或想法", "session_ids": ["对应真实session_id"]}
  ]
}
规则：
1. 严格忠实于输入内容，绝不编造输入中未出现的事实、数字、人名或承诺。
2. 每条要点都必须引用输入中真实存在的 session_id（放在 session_ids 数组中，可引用 1 个或多个）；严禁虚构或改写 session_id。
3. 将重复或高度相关的跨场讨论合并成清晰的主线结论，不要机械复述每场原文。
4. 若本周期没有 voice_note 类型会话，或没有明确待跟进事项，对应数组输出 []。`

	relistenSystemPrompt = `你是一个严谨的多模态原声复听核实助手。你会收到一段不超过 60 秒的原始录音片段（Ogg Opus）、该片段前后各最多 3 句现有转写上下文，以及用户需要核实的具体问题。请直接仔细听取原声音频，输出一个合法 JSON 对象（不要输出任何额外说明或 Markdown 代码块）：
{
  "excerpt_transcript": "基于原声仔细复听还原的精准逐字文本（保留原话与停顿语气，不脑补）",
  "answer": "针对用户 question 的直接、准确回答；若原声未提及或无法听清，请如实说明",
  "confidence": "high | medium | low",
  "notes": "置信度说明：例如原声是否清晰、与原逐字稿是否存在听错差异、是否存在背景噪音/多人重叠/音频截断"
}
硬性规则：
1. 一切以听到的原始音频为准；现有逐字稿仅作上下文参考，可能存在 ASR 听错字。
2. 严禁编造或脑补原声中听不清的数字、人名、术语或承诺；听不清时务必降低 confidence（设为 low 或 medium）并在 notes 中诚实说明。
3. 只返回严格合法的 JSON 对象，不要附加额外 Markdown 包裹。`
)

func (c *OpenAICompatLLM) GenerateDigest(ctx context.Context, req DigestRequest) (DigestResult, error) {
	if len(req.Sessions) == 0 {
		return DigestResult{
			MainConclusions: []DigestItem{},
			FollowUps:       []DigestItem{},
			VoiceNotes:      []DigestItem{},
		}, nil
	}

	userMsg := openAIChatMessage{
		Role:    "user",
		Content: buildDigestUserPrompt(req),
	}
	rawJSON, usage, err := c.chatCompletionJSON(ctx, digestSystemPrompt, userMsg, 0.2)
	if err != nil {
		return DigestResult{Usage: usage}, err
	}

	var parsed DigestResult
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return DigestResult{Usage: usage}, fmt.Errorf("decode LLM digest JSON: %w", err)
	}

	validIDs := make(map[string]bool, len(req.Sessions))
	for _, s := range req.Sessions {
		if id := strings.TrimSpace(s.SessionID); id != "" {
			validIDs[id] = true
		}
	}

	out := DigestResult{
		Overview:        strings.TrimSpace(parsed.Overview),
		MainConclusions: sanitizeDigestItems(parsed.MainConclusions, validIDs),
		FollowUps:       sanitizeDigestItems(parsed.FollowUps, validIDs),
		VoiceNotes:      sanitizeDigestItems(parsed.VoiceNotes, validIDs),
		Usage:           usage,
	}
	if out.Overview == "" && len(out.MainConclusions) == 0 && len(out.FollowUps) == 0 && len(out.VoiceNotes) == 0 {
		return DigestResult{Usage: usage}, errors.New("LLM digest response contained no summary content")
	}
	return out, nil
}

func (c *OpenAICompatLLM) RelistenAudio(ctx context.Context, req RelistenRequest) (RelistenResult, error) {
	if len(req.AudioData) == 0 {
		return RelistenResult{}, errors.New("relisten audio data is empty")
	}
	if strings.TrimSpace(req.Question) == "" {
		return RelistenResult{}, errors.New("relisten question is required")
	}

	audioFormat := cmp.Or(strings.ToLower(strings.TrimSpace(req.AudioFormat)), DefaultAudioGroundedFormat)
	userMsg := openAIChatMessage{
		Role: "user",
		Parts: []openAIChatContentPart{
			{
				Type: "text",
				Text: buildRelistenUserPrompt(req),
			},
			{
				Type: "input_audio",
				InputAudio: &openAIChatInputAudio{
					Data:   base64.StdEncoding.EncodeToString(req.AudioData),
					Format: audioFormat,
				},
			},
		},
	}

	rawJSON, usage, err := c.chatCompletionJSON(ctx, relistenSystemPrompt, userMsg, 0)
	if err != nil {
		return RelistenResult{Usage: usage}, err
	}

	var parsed RelistenResult
	if err := json.Unmarshal([]byte(rawJSON), &parsed); err != nil {
		return RelistenResult{Usage: usage}, fmt.Errorf("decode LLM relisten JSON: %w", err)
	}

	out := RelistenResult{
		ExcerptTranscript: strings.TrimSpace(parsed.ExcerptTranscript),
		Answer:            strings.TrimSpace(parsed.Answer),
		Confidence:        normalizeRelistenConfidence(parsed.Confidence),
		Notes:             strings.TrimSpace(parsed.Notes),
		Usage:             usage,
	}
	if out.ExcerptTranscript == "" && out.Answer == "" {
		return RelistenResult{Usage: usage}, errors.New("LLM relisten response missing excerpt_transcript and answer")
	}
	return out, nil
}

func normalizeRelistenConfidence(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high", "medium", "low":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "medium"
	}
}

func sanitizeDigestItems(items []DigestItem, validIDs map[string]bool) []DigestItem {
	out := make([]DigestItem, 0, len(items))
	for _, it := range items {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		ids := make([]string, 0, len(it.SessionIDs))
		for _, id := range it.SessionIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed != "" && validIDs[trimmed] && !slices.Contains(ids, trimmed) {
				ids = append(ids, trimmed)
			}
		}
		out = append(out, DigestItem{
			Text:       text,
			SessionIDs: ids,
		})
	}
	return out
}

func buildDigestUserPrompt(req DigestRequest) string {
	var b strings.Builder
	periodLabel := "日简报"
	if strings.EqualFold(strings.TrimSpace(req.PeriodType), "weekly") {
		periodLabel = "周简报"
	}
	fmt.Fprintf(&b, "简报周期：%s (%s)\n", periodLabel, req.PeriodKey)
	if req.From != "" || req.To != "" {
		fmt.Fprintf(&b, "时间范围：%s ~ %s", req.From, req.To)
		if req.Timezone != "" {
			fmt.Fprintf(&b, " (%s)", req.Timezone)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "有效会话数：%d\n\n会话明细：\n", len(req.Sessions))

	totalRunes := 0
	for idx, s := range req.Sessions {
		var entry strings.Builder
		fmt.Fprintf(&entry, "%d. session_id=%s | kind=%s | 开始=%s | 时长=%ds | 标题=%s\n",
			idx+1, s.SessionID, s.Kind, s.StartedAt, max(int64(0), s.DurationMs)/1000, cmp.Or(strings.TrimSpace(s.Title), "(无标题)"))
		if len(s.Speakers) > 0 {
			fmt.Fprintf(&entry, "   参与人: %s\n", strings.Join(s.Speakers, ", "))
		}
		if len(s.Tags) > 0 {
			fmt.Fprintf(&entry, "   标签: %s\n", strings.Join(s.Tags, ", "))
		}
		if summary := strings.TrimSpace(s.Summary); summary != "" {
			fmt.Fprintf(&entry, "   摘要: %s\n", summary)
		}
		if len(s.KeyConclusions) > 0 {
			entry.WriteString("   关键结论:\n")
			for _, kc := range s.KeyConclusions {
				if trimmed := strings.TrimSpace(kc); trimmed != "" {
					fmt.Fprintf(&entry, "   - %s\n", trimmed)
				}
			}
		}
		entry.WriteByte('\n')

		block := entry.String()
		runes := utf8.RuneCountInString(block)
		if totalRunes+runes > maxPromptTranscriptRunes {
			b.WriteString("[... 后续会话因长度限制已截断 ...]\n")
			break
		}
		b.WriteString(block)
		totalRunes += runes
	}
	return b.String()
}

func formatRelistenLine(line RelistenContextLine) string {
	return fmt.Sprintf("[seq=%d %dms-%dms] %s: %s\n",
		line.Seq, max(int64(0), line.StartMs), max(int64(0), line.EndMs), cmp.Or(strings.TrimSpace(line.Speaker), "unknown"), strings.TrimSpace(line.Text))
}

func buildRelistenUserPrompt(req RelistenRequest) string {
	var b strings.Builder
	b.WriteString("会话元信息：\n")
	if t := strings.TrimSpace(req.SessionTitle); t != "" {
		fmt.Fprintf(&b, "- 标题: %s\n", t)
	}
	if st := strings.TrimSpace(req.SourceType); st != "" {
		fmt.Fprintf(&b, "- 来源类型: %s\n", st)
	}
	if sa := strings.TrimSpace(req.SourceApp); sa != "" {
		fmt.Fprintf(&b, "- 应用: %s\n", sa)
	}
	if sa := strings.TrimSpace(req.StartedAt); sa != "" {
		fmt.Fprintf(&b, "- 会话开始时间: %s\n", sa)
	}
	fmt.Fprintf(&b, "- 复听区间: %d ms ~ %d ms (时长 %.1f 秒)\n\n",
		req.StartMs, req.EndMs, float64(max(int64(0), req.EndMs-req.StartMs))/1000.0)

	fmt.Fprintf(&b, "需要核实的问题：\n%s\n\n", strings.TrimSpace(req.Question))

	if len(req.ContextBefore) > 0 {
		b.WriteString("复听区间前文上下文（最多 3 句，仅供参考）：\n")
		for _, line := range req.ContextBefore {
			b.WriteString(formatRelistenLine(line))
		}
		b.WriteByte('\n')
	}
	if len(req.ExcerptLines) > 0 {
		b.WriteString("复听区间现有 ASR 逐字稿（可能存在错漏，请以附件原声为准）：\n")
		for _, line := range req.ExcerptLines {
			b.WriteString(formatRelistenLine(line))
		}
		b.WriteByte('\n')
	}
	if len(req.ContextAfter) > 0 {
		b.WriteString("复听区间后文上下文（最多 3 句，仅供参考）：\n")
		for _, line := range req.ContextAfter {
			b.WriteString(formatRelistenLine(line))
		}
		b.WriteByte('\n')
	}
	b.WriteString("请直接听取所附 Ogg Opus 原声片段并输出 JSON 结果。")
	return b.String()
}
