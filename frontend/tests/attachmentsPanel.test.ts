import { strict as assert } from "node:assert";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const panel = readFileSync(new URL("../src/components/AttachmentsPanel.tsx", import.meta.url), "utf8");
const list = readFileSync(new URL("../src/components/MessageList.tsx", import.meta.url), "utf8");
const attachments = readFileSync(new URL("../src/components/MessageAttachments.tsx", import.meta.url), "utf8");

test("attachment sidebar exposes an accessible target and loads the original message context", () => {
  assert.match(panel, /aria-label=\{t\("view_message_in_conversation"\)\}/);
  assert.match(panel, /onClick=\{\(\) => void openMessage\(entry\)\}/);
  assert.match(panel, /await onOpenMessage\(entry\.message\)/);
  const open = list.slice(list.indexOf("const openAttachmentMessage"), list.indexOf("const closeHistoricalContext"));
  assert.match(open, /GetMessageContext\(conversationId, message\.protocolMsgId\)/);
  assert.match(open, /request !== contextRequestRef\.current/);
  assert.match(open, /setPendingPinId\(context\.targetMessageId\)/);
  assert.match(open, /setShowAttachments\(false\)/);
  assert.match(open, /setSelectedThreadId\(context\.targetMessageId\)/);
});

test("sidebar previews receive the original message and shared action handlers", () => {
  assert.match(panel, /galleryMessages=\{\[entry\.message\]\}/);
  assert.match(panel, /messageHandlers=\{messageHandlers\}/);
  assert.match(panel, /currentUserId=\{currentUserId\}/);
  assert.match(panel, /providerInstanceId=\{providerInstanceId\}/);
  assert.doesNotMatch(panel, /split\("::"/);
  assert.match(attachments, /openFullSizeImage\(attachment, visualMediaAttachments\.indexOf\(attachment\)\)/);
  const playVideo = attachments.slice(attachments.indexOf("const handlePlayVideo"), attachments.indexOf("const handlePdfClick"));
  assert.match(playVideo, /setSelectedImageIndex\(visualMediaAttachments\.indexOf\(attachment\)\)/);
});

test("refreshing sidebar reactions does not unmount an open preview", () => {
  assert.match(list, /invalidateQueries\(\{ queryKey: \["attachment-messages", conversationId\] \}\)/);
  assert.match(panel, /loading && messages\.length === 0/);
  const events = readFileSync(new URL("../src/hooks/useMessageEvents.ts", import.meta.url), "utf8");
  assert.match(events, /invalidateQueries\(\{ queryKey: \["attachment-messages", reaction\.conversationId\] \}\)/);
});
