use std::io::{Error, ErrorKind};
use std::time::Duration;

use tokio::io::{AsyncRead, AsyncWrite};
use tokio::time::{Instant, sleep_until, timeout};

use mclib::packets::play::KeepAlive;
use mclib::packets::play::clientbound::{
    ChunkBatchFinished, ChunkDataAndUpdateLight, EmptyChunkSection, GameEvent, Heightmap, Login,
    SetCenterChunk, SetDefaultSpawnPosition, SynchronizePlayerPosition,
};
use mclib::packets::play::serverbound::ConfirmTeleportation;
use mclib::{MCBitSet, MCPosition, MCType, PacketFrame, ProtocolError};

use crate::ConnectionError;
use crate::connection::{Connection, READ_TIMEOUT};

/// How often a new Keep Alive request is sent while none is outstanding.
const KEEP_ALIVE_INTERVAL: Duration = Duration::from_secs(10);
/// How long a Keep Alive reply or the teleport confirmation may take.
const RESPONSE_TIMEOUT: Duration = Duration::from_secs(15);

/// The initial position packet is sent by [`run`]; [`serve`] then waits for the
/// client to confirm it before releasing the world.
pub async fn run(connection: &mut Connection) -> Result<(), ConnectionError> {
    connection
        .write_frame(
            0x32,
            Login {
                entity_id: 1.into(),
                is_hardcore: false.into(),
                dimensions: vec!["minecraft:overworld".into()].into(),
                max_players: 1.into(),
                view_distance: 2.into(),
                simulation_distance: 2.into(),
                reduced_debug_info: false.into(),
                enable_respawn_screen: true.into(),
                limited_crafting: false.into(),
                // The exported dimension registry begins with overworld.
                dimension_type: 0.into(),
                dimension_name: "minecraft:overworld".into(),
                hashed_seed: 0.into(),
                game_mode: 3.into(),
                previous_game_mode: 0.into(),
                is_debug: false.into(),
                is_flat: true.into(),
                death_location: None,
                portal_cooldown: 0.into(),
                sea_level: 63.into(),
                online_mode: false.into(),
                enforces_secure_chat: false.into(),
            }
            .pack()?,
        )
        .await?;
    let position = SynchronizePlayerPosition {
        teleport_id: 1.into(),
        x: 8.0.into(),
        y: 100.0.into(),
        z: 8.0.into(),
        velocity_x: 0.0.into(),
        velocity_y: 0.0.into(),
        velocity_z: 0.0.into(),
        yaw: 0.0.into(),
        pitch: 0.0.into(),
        flags: 0.into(),
    };
    connection.write_frame(0x49, position.pack()?).await?;
    let (mut reader, mut writer) = connection.stream.split();
    serve(&mut reader, &mut writer, &position).await
}

/// The resolved Play state. World data and Keep Alive only flow once the
/// teleport has been confirmed.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Phase {
    /// Waiting for the teleport confirmation; no world data or Keep Alive is sent.
    AwaitingTeleport,
    /// The confirmation arrived and the world is live; Keep Alive is maintained.
    Playing,
}

/// Drives the connection after the initial position packet.
///
/// The teleport confirmation is the single gate for world data: nothing beyond
/// the position packet is sent until the client echoes the exact sent ID,
/// position and rotation, and the world payload is then released once in its
/// established order. Keep Alive starts immediately after the world payload and
/// continues at a fixed interval.
///
/// The teleport deadline is tracked separately from the Keep Alive reply
/// deadline, so a prompt Keep Alive can never keep a session alive that never
/// confirmed the teleport. A repeated or mismatched confirmation, and any Keep
/// Alive reply that arrives before the confirmation, are protocol errors. While
/// a Keep Alive reply is outstanding, unrelated packets do not extend its
/// deadline. Any expired deadline is a fatal timeout.
async fn serve(
    reader: &mut (impl AsyncRead + Unpin),
    writer: &mut (impl AsyncWrite + Unpin),
    position: &SynchronizePlayerPosition,
) -> Result<(), ConnectionError> {
    // Both borrowed halves stay in this task. Pin each full-frame read across
    // timer events so a partial frame is never cancelled and restarted.
    let teleport_deadline = Instant::now() + RESPONSE_TIMEOUT;
    let mut phase = Phase::AwaitingTeleport;
    let mut keep_alive_id = 0_i64;
    let mut pending: Option<i64> = None;
    let mut keep_alive_sent_at = teleport_deadline;
    loop {
        let read = timeout(READ_TIMEOUT, PacketFrame::read(&mut *reader));
        tokio::pin!(read);
        let frame = loop {
            let deadline = match (phase, pending) {
                (Phase::AwaitingTeleport, _) => teleport_deadline,
                (Phase::Playing, Some(_)) => keep_alive_sent_at + RESPONSE_TIMEOUT,
                (Phase::Playing, None) => keep_alive_sent_at + KEEP_ALIVE_INTERVAL,
            };
            tokio::select! {
                biased;
                () = sleep_until(deadline) => {
                    if phase == Phase::AwaitingTeleport {
                        return Err(Error::new(ErrorKind::TimedOut, "teleport acknowledgement timed out").into());
                    }
                    if pending.is_some() {
                        return Err(Error::new(ErrorKind::TimedOut, "keep alive response timed out").into());
                    }
                    keep_alive_id = keep_alive_id.checked_add(1).ok_or(ProtocolError::Overflow)?;
                    send_keep_alive(&mut *writer, keep_alive_id).await?;
                    pending = Some(keep_alive_id);
                    keep_alive_sent_at = Instant::now();
                }
                result = &mut read => {
                    break result.map_err(|_| Error::new(ErrorKind::TimedOut, "frame read timed out"))??;
                }
            }
        };
        let mut body = frame.body.as_slice();
        match frame.packet_id.0 {
            0 => {
                // The confirmation must echo the sent ID, position and rotation
                // exactly, and it may only arrive once.
                if phase == Phase::Playing {
                    return Err(ProtocolError::InvalidData.into());
                }
                let confirmation = ConfirmTeleportation::unpack(&mut body)?;
                if confirmation.teleport_id != position.teleport_id
                    || confirmation.x != position.x
                    || confirmation.y != position.y
                    || confirmation.z != position.z
                    || confirmation.yaw != position.yaw
                    || confirmation.pitch != position.pitch
                {
                    return Err(ProtocolError::InvalidData.into());
                }
                log::info!("Play teleport acknowledged by client");
                send_world(&mut *writer).await?;
                phase = Phase::Playing;
                // Keep Alive begins immediately after the world payload.
                keep_alive_id = keep_alive_id
                    .checked_add(1)
                    .ok_or(ProtocolError::Overflow)?;
                send_keep_alive(&mut *writer, keep_alive_id).await?;
                pending = Some(keep_alive_id);
                keep_alive_sent_at = Instant::now();
            }
            0x1C => {
                // No Keep Alive has been sent before the confirmation, so a
                // reply arriving now is out of order and must not be accepted.
                if phase == Phase::AwaitingTeleport {
                    return Err(ProtocolError::InvalidData.into());
                }
                let reply = KeepAlive::unpack(&mut body)?;
                if pending != Some(reply.id.0) {
                    return Err(ProtocolError::InvalidData.into());
                }
                pending = None;
            }
            // No movement, interactions or world simulation in this demo.
            _ => continue,
        }
        if !body.is_empty() {
            return Err(ProtocolError::InvalidData.into());
        }
    }
}

async fn send_keep_alive(
    writer: &mut (impl AsyncWrite + Unpin),
    id: i64,
) -> Result<(), ConnectionError> {
    write_packet(writer, 0x2D, KeepAlive { id: id.into() }.pack()?).await
}

/// Sends the fixed world payload in its established order.
///
/// Called exactly once, only after the teleport confirmation.
async fn send_world(writer: &mut (impl AsyncWrite + Unpin)) -> Result<(), ConnectionError> {
    write_packet(
        writer,
        0x63,
        SetDefaultSpawnPosition {
            dimension: "minecraft:overworld".into(),
            location: MCPosition { x: 8, y: 100, z: 8 },
            yaw: 0.0.into(),
            pitch: 0.0.into(),
        }
        .pack()?,
    )
    .await?;
    write_packet(
        writer,
        0x27,
        GameEvent {
            event: 13.into(),
            value: 0.0.into(),
        }
        .pack()?,
    )
    .await?;
    write_packet(
        writer,
        0x60,
        SetCenterChunk {
            x: 0.into(),
            z: 0.into(),
        }
        .pack()?,
    )
    .await?;
    // Overworld covers -64..320: 24 sections and 26 light layers.
    // Air is static block-state ID 0; the_void is exported biome ID 59.
    let section = EmptyChunkSection { biome: 59.into() }.pack()?;
    let mut mask = MCBitSet::default();
    for layer in 0..26 {
        mask.set(layer);
    }
    let chunk = ChunkDataAndUpdateLight {
        x: 0.into(),
        z: 0.into(),
        heightmaps: [1, 4, 5]
            .into_iter()
            .map(|kind| Heightmap {
                kind: kind.into(),
                // 256 zero heights packed at nine bits, seven per long.
                data: vec![0.into(); 37].into(),
            })
            .collect::<Vec<_>>()
            .into(),
        data: section.repeat(24).into(),
        block_entities: Vec::new().into(),
        sky_light_mask: mask.clone(),
        block_light_mask: MCBitSet::default(),
        empty_sky_light_mask: MCBitSet::default(),
        empty_block_light_mask: mask,
        sky_light: vec![vec![255; 2048].into(); 26].into(),
        block_light: Vec::new().into(),
    };
    write_packet(writer, 0x0C, Vec::new()).await?;
    write_packet(writer, 0x2E, chunk.pack()?).await?;
    write_packet(writer, 0x0B, ChunkBatchFinished { size: 1.into() }.pack()?).await?;
    Ok(())
}

async fn write_packet(
    writer: &mut (impl AsyncWrite + Unpin),
    packet_id: i32,
    body: Vec<u8>,
) -> Result<(), ConnectionError> {
    PacketFrame::new(packet_id, body).write(writer).await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{AsyncWriteExt, DuplexStream, duplex, split};
    use tokio::task::JoinHandle;
    use tokio::time::advance;

    fn position() -> SynchronizePlayerPosition {
        SynchronizePlayerPosition {
            teleport_id: 1.into(),
            x: 8.0.into(),
            y: 100.0.into(),
            z: 8.0.into(),
            velocity_x: 0.0.into(),
            velocity_y: 0.0.into(),
            velocity_z: 0.0.into(),
            yaw: 0.0.into(),
            pitch: 0.0.into(),
            flags: 0.into(),
        }
    }

    fn confirmation(yaw: f32) -> ConfirmTeleportation {
        ConfirmTeleportation {
            teleport_id: 1.into(),
            x: 8.0.into(),
            y: 100.0.into(),
            z: 8.0.into(),
            yaw: yaw.into(),
            pitch: 0.0.into(),
        }
    }

    async fn connected() -> (DuplexStream, JoinHandle<Result<(), ConnectionError>>) {
        let (client, server) = duplex(8192);
        let task = tokio::spawn(async move {
            let (mut reader, mut writer) = split(server);
            serve(&mut reader, &mut writer, &position()).await
        });
        (client, task)
    }

    async fn confirm(client: &mut DuplexStream, yaw: f32) {
        PacketFrame::new(0, confirmation(yaw).pack().unwrap())
            .write(client)
            .await
            .unwrap();
        tokio::task::yield_now().await;
    }

    async fn receive(client: &mut DuplexStream) -> PacketFrame {
        PacketFrame::read(client).await.unwrap()
    }

    async fn receive_keep_alive(client: &mut DuplexStream) -> KeepAlive {
        let frame = receive(client).await;
        assert_eq!(frame.packet_id.0, 0x2D);
        KeepAlive::unpack(&mut frame.body.as_slice()).unwrap()
    }

    async fn echo(client: &mut DuplexStream, packet: KeepAlive) {
        PacketFrame::new(0x1C, packet.pack().unwrap())
            .write(client)
            .await
            .unwrap();
        tokio::task::yield_now().await;
    }

    async fn expect_world(client: &mut DuplexStream) {
        for id in [0x63, 0x27, 0x60, 0x0C, 0x2E, 0x0B] {
            assert_eq!(receive(client).await.packet_id.0, id);
        }
    }

    #[tokio::test]
    async fn withholds_world_data_until_confirmation() {
        let (mut client, task) = connected().await;
        // With no confirmation the server stays silent: no world data leaks.
        assert!(
            tokio::time::timeout(Duration::from_millis(50), PacketFrame::read(&mut client))
                .await
                .is_err()
        );
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        assert_eq!(receive(&mut client).await.packet_id.0, 0x2D);
        task.abort();
    }

    #[tokio::test(start_paused = true)]
    async fn world_data_and_keep_alive_follow_confirmation_only() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        let first = receive_keep_alive(&mut client).await;
        assert_eq!(first.id.0, 1);
        echo(&mut client, first).await;
        advance(KEEP_ALIVE_INTERVAL).await;
        let second = receive_keep_alive(&mut client).await;
        assert_eq!(second.id.0, 2);
        assert!(!task.is_finished());
        task.abort();
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_a_repeated_confirmation() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        receive_keep_alive(&mut client).await;
        confirm(&mut client, 0.0).await;
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_keep_alive_before_confirmation() {
        let (mut client, task) = connected().await;
        PacketFrame::new(0x1C, KeepAlive { id: 1.into() }.pack().unwrap())
            .write(&mut client)
            .await
            .unwrap();
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn ignores_unrelated_packets_before_confirmation() {
        let (mut client, task) = connected().await;
        PacketFrame::new(0x0D, Vec::new())
            .write(&mut client)
            .await
            .unwrap();
        tokio::task::yield_now().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        assert!(!task.is_finished());
        task.abort();
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_wrong_teleport_position() {
        let (mut client, task) = connected().await;
        let mut confirmation = confirmation(0.0);
        confirmation.y.0 = 99.0;
        PacketFrame::new(0, confirmation.pack().unwrap())
            .write(&mut client)
            .await
            .unwrap();
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_wrong_teleport_rotation() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 1.0).await;
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn teleport_deadline_fires_without_confirmation() {
        let (mut client, task) = connected().await;
        // Keep the client idle; the confirmation never arrives.
        tokio::task::yield_now().await;
        advance(RESPONSE_TIMEOUT).await;
        assert!(
            matches!(task.await.unwrap(), Err(ConnectionError::Io(error)) if error.kind() == ErrorKind::TimedOut)
        );
        drop(client);
    }

    #[tokio::test(start_paused = true)]
    async fn keep_alive_deadline_is_independent_after_confirmation() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        receive_keep_alive(&mut client).await;
        // No Keep Alive reply is sent; its reply deadline expires.
        advance(RESPONSE_TIMEOUT).await;
        assert!(
            matches!(task.await.unwrap(), Err(ConnectionError::Io(error)) if error.kind() == ErrorKind::TimedOut)
        );
    }

    #[tokio::test(start_paused = true)]
    async fn unrelated_packets_do_not_reset_reply_deadline() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        receive_keep_alive(&mut client).await;
        for _ in 0..3 {
            advance(Duration::from_secs(4)).await;
            PacketFrame::new(0x0D, Vec::new())
                .write(&mut client)
                .await
                .unwrap();
            tokio::task::yield_now().await;
        }
        advance(Duration::from_secs(4)).await;
        assert!(
            matches!(task.await.unwrap(), Err(ConnectionError::Io(error)) if error.kind() == ErrorKind::TimedOut)
        );
    }

    #[tokio::test(start_paused = true)]
    async fn timer_survives_partial_read() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        let first = receive_keep_alive(&mut client).await;
        echo(&mut client, first.clone()).await;
        client.write_all(&[3]).await.unwrap();
        tokio::task::yield_now().await;
        advance(KEEP_ALIVE_INTERVAL).await;
        let second = receive_keep_alive(&mut client).await;
        assert_ne!(second.id, first.id);
        client.write_all(&[0x0D, 0, 0]).await.unwrap();
        echo(&mut client, second.clone()).await;
        advance(KEEP_ALIVE_INTERVAL).await;
        let third = receive_keep_alive(&mut client).await;
        assert_ne!(third.id, second.id);
        assert!(!task.is_finished());
        task.abort();
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_trailing_keep_alive_bytes() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        let packet = receive_keep_alive(&mut client).await;
        let mut body = packet.pack().unwrap();
        body.push(0);
        PacketFrame::new(0x1C, body)
            .write(&mut client)
            .await
            .unwrap();
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }

    #[tokio::test(start_paused = true)]
    async fn rejects_wrong_keep_alive_id() {
        let (mut client, task) = connected().await;
        confirm(&mut client, 0.0).await;
        expect_world(&mut client).await;
        let mut packet = receive_keep_alive(&mut client).await;
        packet.id.0 += 1;
        echo(&mut client, packet).await;
        assert!(matches!(
            task.await.unwrap(),
            Err(ConnectionError::Protocol(ProtocolError::InvalidData))
        ));
    }
}
