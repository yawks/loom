import { strict as assert } from "node:assert";
import { test } from "node:test";
import { messageMutationActions } from "../src/lib/messageActionPolicy.ts";

test("unsupported or not-yet-loaded capabilities hide message mutations", () => {
  assert.deepEqual(messageMutationActions(undefined, true), { canEdit: false, canDelete: false });
  assert.deepEqual(messageMutationActions({}, true), { canEdit: false, canDelete: false });
  assert.deepEqual(messageMutationActions({ supportsEditMessage: false, supportsDeleteMessage: false }, true),
    { canEdit: false, canDelete: false });
});

test("own messages expose only supported mutation operations", () => {
  assert.deepEqual(messageMutationActions({ supportsEditMessage: true }, true), { canEdit: true, canDelete: false });
  assert.deepEqual(messageMutationActions({ supportsDeleteMessage: true }, true), { canEdit: false, canDelete: true });
  assert.deepEqual(messageMutationActions({ supportsEditMessage: true, supportsDeleteMessage: true }, true),
    { canEdit: true, canDelete: true });
});

test("received messages cannot be edited or deleted without an explicit deletion permission", () => {
  const capabilities = { supportsEditMessage: true, supportsDeleteMessage: true };
  assert.deepEqual(messageMutationActions(capabilities, false), { canEdit: false, canDelete: false });
  assert.deepEqual(messageMutationActions(capabilities, false, true, true), { canEdit: false, canDelete: true });
  assert.deepEqual(messageMutationActions(capabilities, true, false), { canEdit: false, canDelete: true });
  assert.deepEqual(messageMutationActions({}, false, true, true), { canEdit: false, canDelete: false });
});
