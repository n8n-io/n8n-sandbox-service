// The SDK's shared volume module imports Node filesystem APIs at load time.
async function unsupported() {
  throw new Error('Shared volumes are not supported in the playground');
}

export {
  unsupported as publishSharedVolume,
  unsupported as getSharedVolume,
  unsupported as listSharedVolumes,
  unsupported as deleteSharedVolume,
};
