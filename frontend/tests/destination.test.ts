import { expect, test } from "bun:test";
import { readFileSync, readdirSync } from "node:fs";
import {
  emptyTaskForm, formToInput, taskFormSchema, withDestinationCredential, withDestinationType, withSettledBank,
  type DestinationTarget,
} from "../src/features/tasks/task-form-model";

function validForm() {
  return { ...emptyTaskForm(), name: "Library", sourceType: "filesystem", destinationCredentialId: "hs", destinationBankId: "library" };
}

test("old task defaults keep memory behavior and opt out of deletion limits and video", () => {
  const input = formToInput(validForm(), {});
  expect(input.destinationType).toBe("memory");
  expect(input.maxDeletePercent).toBe(0);
  expect(input.filePolicy.videos).toBe(false);
});

test("a knowledge request does not submit hidden memory settings", () => {
  const v = validForm();
  v.destinationType = "knowledge";
  v.knowledgeStrategy = "manuals";
  v.retainStrategy = "meetings";
  v.metadataRows = [{ key: "old", value: "reference" }];
  v.inlineMultimodalMode = "override";
  v.inlineMultimodalEnabled = true;
  v.observationScopeMode = "override";
  v.maxDeletePercent = 20;
  const input = formToInput(v, {});
  expect(input.destinationType).toBe("knowledge");
  expect(input.knowledgeStrategy).toBe("manuals");
  expect(input.maxDeletePercent).toBe(20);
  expect(input.retainStrategy ?? "").toBe("");
  expect(input.customMetadata ?? {}).toEqual({});
  expect(input.inlineMultimodalEnabled ?? false).toBe(false);
  expect(input.observationScopeMode ?? "global").toBe("global");
});

test("reject reserved task tags and invalid limits", () => {
  const schema = taskFormSchema([]);
  expect(schema.safeParse(validForm()).success).toBe(true);
  for (const maxDeletePercent of [-1, 25.5, 101]) {
    expect(schema.safeParse({ ...validForm(), maxDeletePercent }).success).toBe(false);
  }
  expect(schema.safeParse({ ...validForm(), customTags: ["ingestion_task:another"] }).success).toBe(false);
});

for (const type of ["memory", "knowledge"] as const) {
  const strategy = type === "memory" ? "retainStrategy" : "knowledgeStrategy";
  const other = type === "memory" ? "knowledge" : "memory";
  const saved: DestinationTarget = {
    destinationType: type, destinationCredentialId: "server-a", destinationBankId: "library",
    knowledgeStrategy: "", retainStrategy: "", [strategy]: "manuals",
  };
  const blank = { destinationBankId: "", knowledgeStrategy: "", retainStrategy: "" };

  test(`${type}: another connection drops the bank and strategy, the saved one restores them`, () => {
    const moved = withDestinationCredential(saved, "server-b", saved);
    expect(moved).toEqual({ ...saved, ...blank, destinationCredentialId: "server-b" });
    expect(withDestinationCredential(moved, "server-a", saved)).toEqual(saved);
    // A new task has nothing saved to restore.
    expect(withDestinationCredential(saved, "server-b")).toEqual(moved);
  });

  test(`${type}: reselecting or first selecting a connection keeps entered values`, () => {
    expect(withDestinationCredential(saved, "server-a", saved)).toBe(saved);
    const unconnected = { ...saved, destinationCredentialId: "" };
    expect(withDestinationCredential(unconnected, "server-a")).toEqual(saved);
  });

  test(`${type}: another bank drops the strategy, the saved bank restores it`, () => {
    const moved = withSettledBank({ ...saved, destinationBankId: "archive" }, "library", saved);
    expect(moved).toEqual({ ...saved, destinationBankId: "archive", [strategy]: "" });
    expect(withSettledBank({ ...moved, destinationBankId: "library" }, "archive", saved)).toEqual(saved);
    // The same bank ID on another server is a different bank.
    const elsewhere = { ...moved, destinationCredentialId: "server-b", destinationBankId: "library" };
    expect(withSettledBank(elsewhere, "archive", saved)[strategy]).toBe("");
  });

  test(`${type}: an unchanged bank or a strategy entered before the bank is kept`, () => {
    const edited = { ...saved, destinationBankId: " library ", [strategy]: "custom" };
    expect(withSettledBank(edited, "library", saved)).toBe(edited);
    expect(withSettledBank(edited, "", saved)).toBe(edited);
  });

  test(`${type}: switching type and back restores the saved target only on its own connection`, () => {
    const away = withDestinationType(saved, other, saved);
    expect(away).toEqual({ ...saved, ...blank, destinationType: other });
    expect(withDestinationType(away, type, saved)).toEqual(saved);
    const elsewhere = { ...away, destinationCredentialId: "server-b" };
    expect(withDestinationType(elsewhere, type, saved)).toEqual({ ...saved, ...blank, destinationCredentialId: "server-b" });
  });
}

const directory = new URL("../src/locales/", import.meta.url);
for (const file of readdirSync(directory).filter(name => name.endsWith(".json"))) {
  test(`destination copy in ${file}`, () => {
    const copy = JSON.parse(readFileSync(new URL(file, directory), "utf8"));
    for (const key of ["type", "knowledge", "knowledgeBanks", "browseKnowledge", "knowledgeHelp", "memoryHelp",
      "knowledgeStrategy", "strategyHelp", "deleteLimit", "deleteLimitHelp", "percentRange", "reservedTag"]) {
      expect(copy.destination[key]?.trim().length).toBeGreaterThan(0);
    }
    expect(copy.destination.reservedTag).toContain("ingestion_task:");
    expect(copy.tasks.reprocess.title).toContain("{{name}}");
    expect(copy.filePolicy.videos?.length).toBeGreaterThan(0);
    expect(copy.runs.mode.reprocess).toBe(copy.tasks.actions.reprocess);
  });
}
