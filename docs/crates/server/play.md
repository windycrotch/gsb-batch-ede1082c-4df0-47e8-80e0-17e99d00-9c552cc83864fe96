# Connection-only Play

Play initializes a spectator in overworld at (8, 100, 8). It sends Login and
the absolute position with zero velocity. The remainder of the world payload —
spawn position, Start waiting for chunks, cache center (0, 0), and one chunk
enclosed by batch start/finish packets — is withheld until the client confirms
the teleport, and is then sent once in that established order. Other bounded
Play frames are discarded: no movement, interaction or world simulation is
implemented. The connection stays open after confirmation. It closes on EOF,
malformed required replies or an expired deadline.

## Teleport confirmation gate

The teleport confirmation is the only condition that releases world data. Until
the client echoes the exact teleport ID, position and rotation that the server
sent, the server sends no spawn position, game event, center chunk, chunk data
or batch-finished packet, and sends no Keep Alive either. The confirmation must
consume the whole body and match ID, x, y, z, yaw and pitch exactly.

Once the confirmation arrives, the world payload is released once and Keep
Alive starts immediately after it. There is only one teleport, so a second
confirmation is a protocol error rather than a silently ignored duplicate.
A confirmation with a mismatched position or rotation is likewise a protocol
error. A Keep Alive reply that arrives before the confirmation is unsolicited —
no Keep Alive has been sent yet — and is also a protocol error. Every one of
these closures ends the connection; none is retried, ignored, or allowed to
advance the world.

## Connection maintenance

After the world payload the server sends a Keep Alive, then one every ten
seconds (measured from the preceding send). Only one request may be
outstanding. Its reply must echo the current ID and consume the whole body;
an unexpected ID or unsolicited reply closes the connection. The reply must
arrive within fifteen seconds. Unrelated packets received while a reply is
outstanding do not extend that deadline.

The teleport deadline is fifteen seconds from Play entry and is tracked
independently of the Keep Alive schedule. Because Keep Alive only starts after
confirmation, an unconfirmed session has no Keep Alive traffic to keep it
alive: if the confirmation never arrives, the teleport deadline closes the
connection regardless of any other client traffic. Conversely, once the world
is live, a client that stops replying to Keep Alive is closed on the reply
deadline even though the teleport already succeeded.

Play borrows the socket's read/write halves inside the existing connection
task. A complete-frame read has a thirty-second deadline and remains pinned
across timer events, so partially received frames survive outbound Keep Alive.
Every deadline expiry reports an I/O `TimedOut` error and closes the socket;
partial frames are never reassembled and a timeout is never treated as a
normal end.

## Chunk encoding

The chunk is all air across overworld's 24 sections (-64 through 319).
Three client heightmaps contain zero relative heights; skylight is full across
26 light layers, block light is empty. Each mask is a VarInt-prefixed byte
array, with little-endian bit ordering; the 26-layer mask is `04 ff ff ff 03`.
The older long-array BitSet encoding causes light-array decoding to misalign. A section includes both block and fluid
counts in 26.3. Single-value palettes have no long-array length prefix.
These layouts were verified against Mojang's official 26.3 server classes
LevelChunkSection, PalettedContainer.Data and ClientboundLevelChunkPacketData.

Air is static block-state ID 0, verified from the official blocks report.
The void biome is ID 59 in our exported registry order, overworld dimension
is ID 0. These assumptions must be updated together with registry exports.
Only the initial chunk is sent, with no persistence or later streaming.

Loopback tests verify the entire sequence, section counts, palette IDs,
heightmaps and light masks. After correcting the mask encoding, an actual
packet captured from the loopback server was decoded completely with the
official 26.3 ClientboundLevelChunkWithLightPacket.STREAM_CODEC and re-encoded
byte-for-byte identically; all 26 sky arrays had length 2048. This verifies
packet wire compatibility, not completion of the client's loading screen.
Real-client loading remains an external check.

## Verification

Real-TCP loopback tests drive the full Handshaking, Login, Configuration and
Play handshake. They assert that no world data appears before the confirmation,
that the world payload and Keep Alive follow it exactly once, that repeated and
mismatched confirmations and pre-confirmation Keep Alive replies close the
socket, and that the teleport and Keep Alive deadlines each close the session
when their own condition times out.

In-memory duplex tests with virtual time cover the same transitions without
socket timing: withheld world data, release-once ordering, repeated and
mismatched confirmations, a Keep Alive reply before confirmation, the
independent teleport and reply deadlines, periodic requests across a partial
frame, non-resetting reply deadlines, and trailing reply bytes.
