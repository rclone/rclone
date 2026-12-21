---
title: "Mail.ru Cloud for VK Workspace"
description: "Access Mail.ru Cloud with a custom domain hosted by VK Workspace"
---

# Mail.ru Cloud for VK Workspace

Choose `mailru-vkworkspace` in `rclone config` for a VK Workspace account on
a custom domain. It uses API v2 for cloud requests that can return HTTP 406
with the standard `mailru` backend.

Enter your full email address and an [app password with full access](/mailru/#configuration).
For an existing Mail.ru remote, change only `type` to `mailru-vkworkspace`.
The configuration keys are the same. Command-line options use the
`--mailru-vkworkspace-` prefix.

To check a remote named `work`, run

```console
rclone lsd work:
rclone about work:
```

File modification times have one-second precision. Public links do not
support expiration or removal through rclone. The `cleanup` command empties
the entire account's trash, even when the remote points to a subdirectory.
