import { Coins } from "lucide-react";
import { FeaturePlaceholder } from "@/app/FeaturePlaceholder";
import { useShell } from "@/app/shell-context";
import { useRouter } from "@/lib/router";

/**
 * Phase 0 route stub for `#/usage`.
 * Phase 1 (#130) replaces internals inside `src/features/usage/` without modifying `src/app/`.
 */
export function UsagePage() {
  const { state } = useRouter();
  const { capabilities } = useShell();
  const budget = capabilities?.budget;

  return (
    <FeaturePlaceholder
      icon={<Coins size={14} />}
      hash={state.hash}
      sectionLabel="系统设置与运维二级工作区"
      title="费用与用量"
      description="按日/周/月查看云端 API 费用趋势、分阶段与分模型拆解、同步价格目录并配置每日预算熔断。"
      rows={[
        {
          title: "每日预算熔断状态",
          subtitle: budget?.tripped
            ? budget.message || "已触发每日预算熔断，可在此页调整上限或临时恢复处理"
            : "当前未触发每日预算熔断；触发时全局顶部将显示红色熔断横幅并直达此页",
          badge: budget?.tripped ? "已熔断" : "正常",
          badgeTone: budget?.tripped ? "danger" : "ok",
        },
        {
          title: "单价同步与费用重算",
          subtitle: "Phase 1 #130 接入 /api/v1/ops/usage/* 全套图表、价格表与预算设置",
          badge: "Phase 1 #130",
        },
      ]}
    />
  );
}
