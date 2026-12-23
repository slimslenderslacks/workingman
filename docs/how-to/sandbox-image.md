# Use the right sandbox image

The image a sandbox is created from decides whether it reaches MCP servers
through the [MCP gateway](mcp-gateway.md).

Sandboxes are created from the prebuilt image
`slimslenderslacks/claude-code-acp:0.90.0` (`workingman-service`'s `ACP_IMAGE` default,
orch `--acp-image`). Its `claude-acp-client` registers `okta-gateway` and
removes `mcp-gateway`, and its `claude` shim does the same for an interactive
`claude` started with `sbx run`. No acp-kit checkout is needed on the host.

An `--acp-kit` (`workingman-service`'s `ACP_KIT`) is optional. Its install step rewrites
`claude-acp-client`, so an older kit undoes the image's okta-gateway client.
At startup, orch warns (`acp_kit_warning`) about a stale kit, or one whose
`IMAGE_VERSION` doesn't match `--acp-image`. The persistent workingman agent's
sandbox is recreated whenever it was built from a different image or kit, and
then checked for `okta-gateway` before the agent starts.
See [The image, and an optional kit](../explanation/mcp-gateway.md#the-image-and-an-optional-kit)
and [Loading the image](../explanation/mcp-gateway.md#loading-the-image).

To run agents in an image with a language tool chain (a JDK, Node, Python),
derive one from this image and register it as a harness: see
[toolchain-image.md](toolchain-image.md).
