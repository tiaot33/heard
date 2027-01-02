import { useEffect, useState } from "react";
import { Button, ConfirmDialog, Dialog } from "@/components/ui";
import { notify } from "@/lib/toast";
import { updateSessionMeta } from "./api";
import type { SessionDetailFull } from "./types";

export interface EditSessionDialogProps {
  open: boolean;
  detail: SessionDetailFull | null;
  onOpenChange: (open: boolean) => void;
  onSaved: () => Promise<void>;
}

export function EditSessionDialog({
  open,
  detail,
  onOpenChange,
  onSaved,
}: EditSessionDialogProps) {
  const [title, setTitle] = useState("");
  const [kind, setKind] = useState("meeting");
  const [tagsText, setTagsText] = useState("");
  const [summary, setSummary] = useState("");
  const [conclusionsText, setConclusionsText] = useState("");
  const [saving, setSaving] = useState(false);

  // Initialize form draft only when opening the dialog or switching session_id,
  // so 3s background polling refreshing `detail` never wipes unsaved user edits.
  const detailSessionId = detail?.session_id ?? "";
  useEffect(() => {
    if (!open || !detail) return;
    setTitle(detail.title || "");
    setKind(detail.kind || "meeting");
    setTagsText((detail.tags ?? []).join(", "));
    setSummary(detail.summary || "");
    setConclusionsText((detail.key_conclusions ?? []).join("\n"));
  }, [open, detailSessionId]); // eslint-disable-line react-hooks/exhaustive-deps

  async function handleSave() {
    if (!detail || saving) return;
    const trimmedTitle = title.trim();
    if (!trimmedTitle) {
      notify.warning("会话标题不能为空");
      return;
    }
    const tags = tagsText
      .split(/[,，\n]/)
      .map((t) => t.trim().replace(/^#/, ""))
      .filter(Boolean);
    const keyConclusions = conclusionsText
      .split("\n")
      .map((l) => l.trim())
      .filter(Boolean);

    setSaving(true);
    try {
      await updateSessionMeta(detail.session_id, {
        title: trimmedTitle,
        kind,
        tags,
        summary: summary.trim(),
        key_conclusions: keyConclusions,
      });
      onOpenChange(false);
      await onSaved();
      notify.success("已更新会话信息");
    } catch (err) {
      notify.error(err instanceof Error ? err.message : "更新会话信息失败");
    } finally {
      setSaving(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={onOpenChange}
      title="编辑会话信息"
      description="修改标题、分类、标签与纪要内容不会影响原始逐字稿。"
      footer={
        <>
          <Button variant="secondary" size="sm" onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button
            variant="primary"
            size="sm"
            disabled={saving}
            onClick={() => void handleSave()}
          >
            {saving ? "保存中…" : "保存修改"}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <div>
          <label
            htmlFor="sess-edit-title"
            className="mb-1 block text-xs font-medium text-[var(--color-text-secondary)]"
          >
            标题
          </label>
          <input
            id="sess-edit-title"
            type="text"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            className="sess-field-input h-9"
          />
        </div>

        <div className="grid grid-cols-2 gap-3">
          <div>
            <label
              htmlFor="sess-edit-kind"
              className="mb-1 block text-xs font-medium text-[var(--color-text-secondary)]"
            >
              会话类型
            </label>
            <select
              id="sess-edit-kind"
              value={kind}
              onChange={(e) => setKind(e.target.value)}
              className="sess-field-select h-9"
            >
              <option value="meeting">会议</option>
              <option value="conversation">对话</option>
              <option value="voice_note">语音备忘</option>
              <option value="media_or_noise">媒体/杂音</option>
            </select>
          </div>
          <div>
            <label
              htmlFor="sess-edit-tags"
              className="mb-1 block text-xs font-medium text-[var(--color-text-secondary)]"
            >
              标签（逗号分隔）
            </label>
            <input
              id="sess-edit-tags"
              type="text"
              value={tagsText}
              onChange={(e) => setTagsText(e.target.value)}
              placeholder="如：产品评审, 声纹校准"
              className="sess-field-input h-9"
            />
          </div>
        </div>

        <div>
          <label
            htmlFor="sess-edit-summary"
            className="mb-1 block text-xs font-medium text-[var(--color-text-secondary)]"
          >
            AI 摘要
          </label>
          <textarea
            id="sess-edit-summary"
            rows={3}
            value={summary}
            onChange={(e) => setSummary(e.target.value)}
            className="sess-edit-textarea"
          />
        </div>

        <div>
          <label
            htmlFor="sess-edit-conclusions"
            className="mb-1 block text-xs font-medium text-[var(--color-text-secondary)]"
          >
            关键要点（每行一条）
          </label>
          <textarea
            id="sess-edit-conclusions"
            rows={3}
            value={conclusionsText}
            onChange={(e) => setConclusionsText(e.target.value)}
            className="sess-edit-textarea"
          />
        </div>
      </div>
    </Dialog>
  );
}

export interface SessionActionConfirmsProps {
  detail: SessionDetailFull | null;
  rerunCorrectOpen: boolean;
  restoreRawOpen: boolean;
  deleteOpen: boolean;
  onCloseRerunCorrect: () => void;
  onCloseRestoreRaw: () => void;
  onCloseDelete: () => void;
  onConfirmRerunCorrect: () => Promise<void>;
  onConfirmRestoreRaw: () => Promise<void>;
  onConfirmDelete: () => Promise<void>;
}

export function SessionActionConfirms({
  detail,
  rerunCorrectOpen,
  restoreRawOpen,
  deleteOpen,
  onCloseRerunCorrect,
  onCloseRestoreRaw,
  onCloseDelete,
  onConfirmRerunCorrect,
  onConfirmRestoreRaw,
  onConfirmDelete,
}: SessionActionConfirmsProps) {
  return (
    <>
      <ConfirmDialog
        open={rerunCorrectOpen}
        onOpenChange={(next) => {
          if (!next) onCloseRerunCorrect();
        }}
        title={detail?.has_manual_edits ? "重跑音频精校将覆盖手动编辑" : "确认重跑音频精校？"}
        description={
          detail?.has_manual_edits
            ? "当前会话包含你手动校对或拆分的逐字稿记录。重新运行音频精校会基于不可变原始转写重新生成校对结果，并覆盖现有手动修改。"
            : "将把「重跑音频精校」任务加入后台队列，基于原声与原始转写重新校对文本与说话人。"
        }
        confirmLabel={detail?.has_manual_edits ? "确认覆盖并重跑" : "开始重跑"}
        tone={detail?.has_manual_edits ? "danger" : "default"}
        onConfirm={onConfirmRerunCorrect}
        onCancel={onCloseRerunCorrect}
      />

      <ConfirmDialog
        open={restoreRawOpen}
        onOpenChange={(next) => {
          if (!next) onCloseRestoreRaw();
        }}
        title="确认还原为原始转写？"
        description="将把逐字稿恢复为最初的 ASR 原始转写基线，清除当前精校与手动编辑结果，并同步刷新统计和搜索索引。"
        confirmLabel="确认还原"
        tone="danger"
        onConfirm={onConfirmRestoreRaw}
        onCancel={onCloseRestoreRaw}
      />

      <ConfirmDialog
        open={deleteOpen}
        onOpenChange={(next) => {
          if (!next) onCloseDelete();
        }}
        title="确认永久删除该会话？"
        description={`将彻底删除「${detail?.title || "未命名会话"}」及其逐字稿、归档音频与关联草稿，此操作不可撤销。`}
        confirmLabel="永久删除"
        tone="danger"
        onConfirm={onConfirmDelete}
        onCancel={onCloseDelete}
      />
    </>
  );
}
