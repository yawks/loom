interface MutationCapabilities {
  supportsEditMessage?: boolean;
  supportsDeleteMessage?: boolean;
}

export function messageMutationActions(
  capabilities: MutationCapabilities | undefined,
  isFromMe: boolean,
  showEdit = true,
  showDeleteForAll = false,
) {
  return {
    canEdit: Boolean(capabilities?.supportsEditMessage && isFromMe && showEdit),
    canDelete: Boolean(capabilities?.supportsDeleteMessage && (isFromMe || showDeleteForAll)),
  };
}
