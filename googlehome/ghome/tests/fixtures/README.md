# Test fixtures — Foyer wire shapes

Foyer answers in **positional JSON arrays** (protobuf field number → array
index, 1-based, `null` holes), so these files look nothing like the DTOs the
CLI emits. Tests load them as files; nothing is embedded as a string literal.

- `mcp-home-graph.json` — a `StructuresService/GetHomeGraph` response, **synthetic**, for `src/mcp/tests.rs`: two homes, and one
  device of each kind a write must refuse, including a lock a user typed as a light, a relay typed as
  a garage door, and a heater on a smart plug.
- `get-traits.json` — a `HomeControlService/GetTraits` response. **Synthetic**, from the shape in
  `docs/api.md`, with a vendor trait no tool may repeat.

## Scrubbing policy (from google-home-cli, which enforces it in `tests/fixture_shapes.rs`)

Every identity-bearing value must be an obvious dummy:

- ids: `home-…`, `room-…`, `dev-…` (never real UUIDs);
- emails: `@example.com` only;
- addresses: `Example St`; coordinates `0.0`;
- partner device ids: `P<n>`; agent ids: `agent-<letter>`;
- the `local_auth_token` slot (`Device[27]`) is absent — a real capture must
  have it removed, it is a live credential for the device.
