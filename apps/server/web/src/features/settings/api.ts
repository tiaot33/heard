import { apiRequest } from "@/lib/api";
import {
  normalizePipelineSettingsResponse,
  type PipelineSettingsResponse,
  type PipelineSettingsUpdateRequest,
  type PipelineTestRequest,
  type PipelineTestResponse,
} from "./types";

export async function getPipelineSettings(
  signal?: AbortSignal,
): Promise<PipelineSettingsResponse> {
  const raw = await apiRequest<Partial<PipelineSettingsResponse>>("/api/v1/settings/pipeline", {
    signal,
  });
  return normalizePipelineSettingsResponse(raw);
}

export async function updatePipelineSettings(
  payload: PipelineSettingsUpdateRequest,
): Promise<PipelineSettingsResponse> {
  const raw = await apiRequest<Partial<PipelineSettingsResponse>>("/api/v1/settings/pipeline", {
    method: "PUT",
    body: payload,
  });
  return normalizePipelineSettingsResponse(raw);
}

export async function testPipelineSettings(
  payload: PipelineTestRequest,
): Promise<PipelineTestResponse> {
  return apiRequest<PipelineTestResponse>("/api/v1/settings/pipeline/test", {
    method: "POST",
    body: payload,
  });
}
