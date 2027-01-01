import { SlidersHorizontal } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useShell } from "@/app/shell-context";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/settings`.
 * Phase 1 (#130) replaces internals inside `src/features/settings/` without modifying `src/app/`.
 */
export function SettingsPage() {
  const { state } = useRouter();
  const { capabilities } = useShell();

  return (
    <FeaturePlaceholder
      icon={<SlidersHorizontal size={14} />}
      hash={state.hash}
      sectionLabel="系统设置与运维二级工作区"
      title="方案配置"
      description="配置语音转写引擎（ASR）、LLM 精校与纪要模型、语义检索向量模型及本地推理节点热切换，支持环境变量锁定标识与未保存离开保护。"
      rows={[
        {
          title: "上下文感知横幅已自动隐藏",
          subtitle: capabilities?.asr_configured
            ? `当前已配置 ASR 后端：${capabilities.asr_backend || "可用"}`
            : "当前位于 #/settings，顶部「未配置 ASR」提醒横幅已自动隐藏，避免重复提示",
          badge: "已自动隐藏",
          badgeTone: "ok",
        },
        {
          title: "URL Hash 路由与浏览器历史",
          subtitle: "刷新页面保持在 #/settings，并可在方案配置 / 费用与用量 / 运维中心 / 热词表间顺畅切换",
          badge: "Phase 0 就绪",
          badgeTone: "ok",
        },
        {
          title: "未保存离开保护（useUnsavedChangesGuard）",
          subtitle: "Phase 1 #130 表单只需调用 useUnsavedChangesGuard(isDirty) 即可接入 ConfirmDialog 与 beforeunload 拦截",
          badge: "共用 Hook",
        },
      ]}
    />
  );
}
