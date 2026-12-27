import { z } from "zod";
import { defaultObservationScope, observationScopeSchema } from "@/features/settings/config-model";
import type { KeyValueRow } from "@/components/key-value-editor";
import type { FilePolicy, FilterGroup, SourceSpec, Task, TaskInput } from "@/lib/types";
import { emptyPipeline, firstInvalidStep, normalizePipeline, type Pipeline } from "./post-processing/model";

export const RESERVED_METADATA_PREFIX = "_ingestion_";
const RESERVED_TAG_PREFIX = "ingestion_task:";

export function isReservedTag(tag: string): boolean {
  return tag.trim().toLowerCase().startsWith(RESERVED_TAG_PREFIX);
}

const filePolicySchema = z.object({
  plainText: z.boolean(),
  documents: z.boolean(),
  images: z.boolean(),
  audios: z.boolean(),
  videos: z.boolean(),
});

/** Messages are i18n keys; translated at render time. */
export const taskFormSchema = (sources: SourceSpec[]) => z
  .object({
    name: z.string().trim().min(1, "validation.required").max(200, "validation.tooLong"),
    enabled: z.boolean(),
    sourceType: z.string().min(1, "validation.required"),
    sourceCredentialId: z.string(),
    sourceConfig: z.record(z.string(), z.unknown()),
    filterMode: z.enum(["simple", "advanced"]),
    filterGroup: z.custom<FilterGroup>(),
    advancedQuery: z.string(),
    destinationType: z.enum(["memory", "knowledge"]),
    destinationCredentialId: z.string().min(1, "validation.required"),
    destinationBankId: z.string().trim().min(1, "validation.required"),
    knowledgeStrategy: z.string(),
    maxDeletePercent: z.number({ error: "destination.percentRange" })
      .int("destination.percentRange").min(0, "destination.percentRange").max(100, "destination.percentRange"),
    retainStrategy: z.string(),
    observationScopeMode: z.enum(["global", "override"]),
    observationScope: observationScopeSchema,
    customTags: z.array(z.string()),
    metadataRows: z.array(z.object({ key: z.string(), value: z.string() })),
    filePolicyMode: z.enum(["global", "override"]),
    inlineMultimodalMode: z.enum(["global", "override"]),
    inlineMultimodalEnabled: z.boolean(),
    filePolicy: filePolicySchema,
    postProcessing: z.custom<Pipeline>(),
    cronExpression: z.string().trim(),
  })
  .superRefine((v, ctx) => {
    const source = sources.find((s) => s.type === v.sourceType);
    if (source && source.credentialTypes.length > 0 && !source.credentialOptional && !v.sourceCredentialId) {
      ctx.addIssue({ code: "custom", path: ["sourceCredentialId"], message: "validation.required" });
    }
    if (v.destinationType === "memory") {
      metadataRowErrors(v.metadataRows).forEach((msg, i) => {
        if (msg) ctx.addIssue({ code: "custom", path: ["metadataRows", i, "key"], message: msg });
      });
    }
    if (v.customTags.some(isReservedTag)) {
      ctx.addIssue({ code: "custom", path: ["customTags"], message: "destination.reservedTag" });
    }
    if (v.filterMode === "advanced" && !v.advancedQuery.trim()) {
      ctx.addIssue({ code: "custom", path: ["advancedQuery"], message: "validation.required" });
    }
    const pp = v.postProcessing;
    if (firstInvalidStep(pp) >= 0 || (pp.enabled && pp.mode === "code" && !pp.code.trim())) {
      ctx.addIssue({ code: "custom", path: ["postProcessing"], message: "postProcessing.errors.invalid" });
    }
  });

export type TaskFormValues = z.infer<ReturnType<typeof taskFormSchema>>;

/** Per-row metadata key error (i18n key) or "" when valid. */
export function metadataRowErrors(rows: KeyValueRow[]): string[] {
  const seen = new Set<string>();
  return rows.map((r) => {
    const k = r.key.trim();
    if (!k) return r.value.trim() ? "metadata.errors.emptyKey" : "";
    if (k.startsWith(RESERVED_METADATA_PREFIX)) return "metadata.errors.reserved";
    if (seen.has(k)) return "metadata.errors.duplicate";
    seen.add(k);
    return "";
  });
}

const DEFAULT_POLICY: FilePolicy = { plainText: true, documents: true, images: false, audios: false, videos: false };

export function emptyTaskForm(): TaskFormValues {
  return {
    name: "",
    enabled: true,
    sourceType: "",
    sourceCredentialId: "",
    sourceConfig: {},
    filterMode: "simple",
    filterGroup: { combinator: "and", rules: [], groups: [] },
    advancedQuery: "",
    destinationType: "memory",
    destinationCredentialId: "",
    destinationBankId: "",
    knowledgeStrategy: "",
    maxDeletePercent: 0,
    retainStrategy: "",
    observationScopeMode: "global",
    observationScope: defaultObservationScope,
    customTags: [],
    metadataRows: [],
    filePolicyMode: "global",
    inlineMultimodalMode: "global",
    inlineMultimodalEnabled: false,
    filePolicy: { ...DEFAULT_POLICY },
    postProcessing: emptyPipeline(),
    cronExpression: "",
  };
}

export function taskToForm(t: Task): TaskFormValues {
  const filter = t.sourceFilter;
  return {
    name: t.name,
    enabled: t.enabled,
    sourceType: t.sourceType,
    sourceCredentialId: t.sourceCredentialId,
    sourceConfig: { ...(t.sourceConfig ?? {}) },
    filterMode: filter.mode,
    filterGroup: structuredClone(filter.expression),
    advancedQuery: filter.advancedQuery,
    destinationType: t.destinationType ?? "memory",
    destinationCredentialId: t.destinationCredentialId,
    destinationBankId: t.destinationBankId,
    knowledgeStrategy: t.knowledgeStrategy ?? "",
    maxDeletePercent: t.maxDeletePercent ?? 0,
    retainStrategy: t.retainStrategy ?? "",
    observationScopeMode: t.observationScopeMode ?? "global",
    observationScope: t.observationScope ?? defaultObservationScope,
    customTags: [...(t.customTags ?? [])],
    metadataRows: Object.entries(t.customMetadata ?? {}).map(([key, value]) => ({ key, value: String(value) })),
    filePolicyMode: t.filePolicyMode === "override" ? "override" : "global",
    inlineMultimodalMode: t.inlineMultimodalMode === "override" ? "override" : "global",
    inlineMultimodalEnabled: t.inlineMultimodalEnabled ?? false,
    filePolicy: { ...DEFAULT_POLICY, ...(t.filePolicy ?? {}) },
    postProcessing: normalizePipeline(t.postProcessing),
    cronExpression: t.cronExpression,
  };
}

/** The bank a task writes to, with the strategies that are only meaningful on that bank. */
export type DestinationTarget = Pick<TaskFormValues,
  "destinationType" | "destinationCredentialId" | "destinationBankId" | "knowledgeStrategy" | "retainStrategy">;

/** Bank and strategies for a type on a connection: the saved ones if they belong there, otherwise blank. */
function targetOn(destinationType: DestinationTarget["destinationType"], destinationCredentialId: string, saved?: DestinationTarget): DestinationTarget {
  const own = saved?.destinationType === destinationType && saved.destinationCredentialId === destinationCredentialId ? saved : undefined;
  return {
    destinationType,
    destinationCredentialId,
    destinationBankId: own?.destinationBankId ?? "",
    knowledgeStrategy: own?.knowledgeStrategy ?? "",
    retainStrategy: own?.retainStrategy ?? "",
  };
}

export function withDestinationType(current: DestinationTarget, type: DestinationTarget["destinationType"], saved?: DestinationTarget): DestinationTarget {
  return type === current.destinationType ? current : targetOn(type, current.destinationCredentialId, saved);
}

export function withDestinationCredential(current: DestinationTarget, credentialId: string, saved?: DestinationTarget): DestinationTarget {
  if (credentialId === current.destinationCredentialId) return current;
  // Values entered before any connection was picked don't belong to another server.
  if (!current.destinationCredentialId) return { ...current, destinationCredentialId: credentialId };
  return targetOn(current.destinationType, credentialId, saved);
}

/** Settles an edited bank ID; `previousBankId` is the bank the current strategies were chosen for. */
export function withSettledBank(current: DestinationTarget, previousBankId: string, saved?: DestinationTarget): DestinationTarget {
  const bank = current.destinationBankId.trim();
  const previous = previousBankId.trim();
  if (bank === previous) return current;
  // A strategy entered before the bank doesn't belong to another bank.
  if (!previous && (current.knowledgeStrategy || current.retainStrategy)) return current;
  const own = targetOn(current.destinationType, current.destinationCredentialId, saved);
  const restore = !!bank && own.destinationBankId.trim() === bank;
  return {
    ...current,
    knowledgeStrategy: restore ? own.knowledgeStrategy : "",
    retainStrategy: restore ? own.retainStrategy : "",
  };
}

/** Options of the other bank type are sent as neutral values, so leftovers in the form never reach the server. */
export function formToInput(v: TaskFormValues, normalizedConfig: Record<string, unknown>) {
  const knowledge = v.destinationType === "knowledge";
  const customMetadata: Record<string, string> = {};
  for (const r of knowledge ? [] : v.metadataRows) {
    const k = r.key.trim();
    if (k) customMetadata[k] = r.value;
  }
  return {
    name: v.name.trim(),
    enabled: v.enabled,
    sourceType: v.sourceType,
    sourceCredentialId: v.sourceCredentialId,
    sourceConfig: normalizedConfig,
    sourceFilter: {
      mode: v.filterMode,
      expression: v.filterGroup,
      advancedQuery: v.filterMode === "advanced" ? v.advancedQuery : "",
    },
    destinationType: v.destinationType,
    destinationCredentialId: v.destinationCredentialId,
    destinationBankId: v.destinationBankId.trim(),
    knowledgeStrategy: knowledge ? v.knowledgeStrategy.trim() : "",
    maxDeletePercent: v.maxDeletePercent,
    retainStrategy: knowledge ? "" : v.retainStrategy,
    observationScopeMode: knowledge ? "global" : v.observationScopeMode,
    observationScope: knowledge ? defaultObservationScope : v.observationScope,
    customTags: v.customTags,
    customMetadata,
    filePolicyMode: v.filePolicyMode,
    inlineMultimodalMode: knowledge ? "global" : v.inlineMultimodalMode,
    inlineMultimodalEnabled: !knowledge && v.inlineMultimodalEnabled,
    filePolicy: { ...v.filePolicy, videos: knowledge && v.filePolicy.videos },
    postProcessing: v.postProcessing,
    cronExpression: v.cronExpression.trim(),
  } satisfies TaskInput;
}

/** Maps a server validation `fields` key to a section id for scrolling. */
export function sectionForField(key: string): string {
  if (key === "name" || key === "enabled") return "general";
  if (key.startsWith("sourceFilter")) return "filters";
  if (key.startsWith("source")) return "source";
  if (key.startsWith("destination") || key === "knowledgeStrategy" || key === "maxDeletePercent") return "destination";
  if (key.startsWith("observationScope")) return "observations";
  if (key === "retainStrategy") return "retain";
  if (key.startsWith("filePolicy")) return "files";
  if (key.startsWith("inlineMultimodal")) return "inline";
  if (key.startsWith("customTags")) return "tags";
  if (key.startsWith("customMetadata")) return "metadata";
  if (key.startsWith("postProcessing")) return "postprocess";
  if (key.startsWith("cron")) return "schedule";
  return "general";
}
