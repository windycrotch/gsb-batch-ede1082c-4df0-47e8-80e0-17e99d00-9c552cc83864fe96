package com.tvd12.gamebox.testing;

import com.tvd12.gamebox.entity.MMOGridRoom;
import com.tvd12.gamebox.entity.MMOPlayer;
import com.tvd12.gamebox.entity.MMORoom;
import com.tvd12.gamebox.entity.MMOUniformGridRoom;
import com.tvd12.gamebox.math.Vec3;
import com.tvd12.test.assertion.Asserts;
import org.testng.annotations.Test;

import java.util.Arrays;
import java.util.Collections;
import java.util.HashSet;
import java.util.List;

public class MMONearbyListConsistencyTest {

    @Test
    public void removePlayerUnlinksImmediatelyTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(10)
            .name("room")
            .build();
        MMOPlayer player1 = new MMOPlayer("player1");
        player1.setPosition(new Vec3(0, 0, 0));
        MMOPlayer player2 = new MMOPlayer("player2");
        player2.setPosition(new Vec3(1, 0, 0));
        room.addPlayer(player1);
        room.addPlayer(player2);
        room.update();

        // when
        room.removePlayer(player2);

        // then
        Asserts.assertEquals(
            player1.getNearbyPlayerNames(),
            Collections.singletonList("player1"),
            false
        );
        Asserts.assertEquals(
            player2.getNearbyPlayerNames(),
            Collections.emptyList(),
            false
        );
    }

    @Test
    public void removeNonInterestPlayerUnlinksImmediatelyTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(10)
            .name("room")
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        observer.setPosition(new Vec3(0, 0, 0));
        MMOPlayer item = new MMOPlayer("item", false);
        item.setPosition(new Vec3(5, 0, 0));
        room.addPlayer(observer);
        room.addPlayer(item);
        room.update();

        // when
        room.removePlayer(item);

        // then
        Asserts.assertEquals(
            observer.getNearbyPlayerNames(),
            Collections.singletonList("observer"),
            false
        );
    }

    @Test
    public void clearRoomEmptiesAllNearbyListsTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(10)
            .name("room")
            .build();
        MMOPlayer player1 = new MMOPlayer("player1");
        player1.setPosition(new Vec3(0, 0, 0));
        MMOPlayer player2 = new MMOPlayer("player2");
        player2.setPosition(new Vec3(1, 0, 0));
        room.addPlayer(player1);
        room.addPlayer(player2);
        room.update();

        // when
        room.removePlayer(player1);
        room.removePlayer(player2);

        // then
        Asserts.assertEquals(
            player1.getNearbyPlayerNames(),
            Collections.emptyList(),
            false
        );
        Asserts.assertEquals(
            player2.getNearbyPlayerNames(),
            Collections.emptyList(),
            false
        );
    }

    @Test
    public void tickModeMovedThenRemovedPlayerUnlinkedTest() {
        // given
        MMOUniformGridRoom room = (MMOUniformGridRoom) MMOUniformGridRoom.builder()
            .updateNearbyOnTick(true)
            .nearbyUpdateIntervalTicks(2)
            .distanceOfInterest(10)
            .maxPlayer(10)
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        MMOPlayer other = new MMOPlayer("other");
        room.setPlayerPosition(observer, new Vec3(0, 0, 0));
        room.setPlayerPosition(other, new Vec3(5, 0, 0));
        room.update();

        // when: the other player moves away and is removed before
        // any refresh could observe the move
        room.setPlayerPosition(other, new Vec3(100, 0, 0));
        room.removePlayer(other);

        // then: the removed player vanishes immediately
        Asserts.assertFalse(observer.getNearbyPlayerNames().contains("other"));
        Asserts.assertEquals(
            other.getNearbyPlayerNames(),
            Collections.emptyList(),
            false
        );

        // when: every remaining player gets his refresh turn
        room.update();

        // then
        Asserts.assertEquals(
            observer.getNearbyPlayerNames(),
            Collections.singletonList("observer"),
            false
        );
    }

    @Test
    public void tickModeRemovedNonInterestPlayerUnlinkedTest() {
        // given
        MMOUniformGridRoom room = (MMOUniformGridRoom) MMOUniformGridRoom.builder()
            .updateNearbyOnTick(true)
            .distanceOfInterest(10)
            .maxPlayer(10)
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        MMOPlayer item = new MMOPlayer("item", false);
        room.setPlayerPosition(observer, new Vec3(0, 0, 0));
        room.setPlayerPosition(item, new Vec3(5, 0, 0));
        room.update();

        // when
        room.setPlayerPosition(item, new Vec3(100, 0, 0));
        room.removePlayer(item);

        // then
        Asserts.assertEquals(
            observer.getNearbyPlayerNames(),
            Collections.singletonList("observer"),
            false
        );
    }

    @Test
    public void nonInterestPlayerMovedExternallyUnlinkedTest() {
        // given
        MMOUniformGridRoom room = (MMOUniformGridRoom) MMOUniformGridRoom.builder()
            .distanceOfInterest(10)
            .maxPlayer(10)
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        MMOPlayer item = new MMOPlayer("item", false);
        room.setPlayerPosition(observer, new Vec3(0, 0, 0));
        room.setPlayerPosition(item, new Vec3(5, 0, 0));

        // when: the item is moved externally (bypassing the room)
        // and the room is notified afterwards
        item.setPosition(new Vec3(100, 0, 0));
        room.setPlayerPosition(item, new Vec3(100, 0, 0));

        // then
        Asserts.assertEquals(
            observer.getNearbyPlayerNames(),
            Collections.singletonList("observer"),
            false
        );
    }

    @Test
    public void tickModeExternalMoveReconciledOnUpdateTest() {
        // given
        MMOUniformGridRoom room = (MMOUniformGridRoom) MMOUniformGridRoom.builder()
            .updateNearbyOnTick(true)
            .distanceOfInterest(10)
            .maxPlayer(10)
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        MMOPlayer far = new MMOPlayer("far");
        room.setPlayerPosition(observer, new Vec3(0, 0, 0));
        room.setPlayerPosition(far, new Vec3(100, 0, 0));
        room.update();

        // when: the far player teleports next to the observer
        // without notifying the room
        far.setPosition(new Vec3(5, 0, 0));
        room.update();

        // then
        Asserts.assertEquals(
            new HashSet<>(observer.getNearbyPlayerNames()),
            new HashSet<>(Arrays.asList("observer", "far"))
        );
        Asserts.assertEquals(
            new HashSet<>(room.searchPlayers(new Vec3(5, 0, 0), 2)),
            new HashSet<>(Collections.singletonList(far))
        );
        Asserts.assertEquals(
            room.searchPlayers(new Vec3(100, 0, 0), 2),
            Collections.emptyList(),
            false
        );
    }

    @Test
    public void failedMoveKeepsNearbyListsUnchangedTest() {
        // given
        MMOGridRoom room = (MMOGridRoom) MMOGridRoom.builder()
            .maxX(100)
            .maxY(100)
            .maxZ(100)
            .cellSize(10)
            .maxPlayer(10)
            .cellRangeOfInterest(1)
            .build();
        MMOPlayer player1 = new MMOPlayer("player1");
        MMOPlayer player2 = new MMOPlayer("player2");
        room.setPlayerPosition(player1, new Vec3(5, 5, 5));
        room.setPlayerPosition(player2, new Vec3(15, 5, 5));
        List<String> nearbyNames1 = player1.getNearbyPlayerNames();
        List<String> nearbyNames2 = player2.getNearbyPlayerNames();

        // when
        Throwable e = Asserts.assertThrows(
            () -> room.setPlayerPosition(player2, new Vec3(200, 0, 0))
        );

        // then
        Asserts.assertEqualsType(e, IllegalArgumentException.class);
        Asserts.assertEquals(
            player1.getNearbyPlayerNames(),
            nearbyNames1,
            false
        );
        Asserts.assertEquals(
            player2.getNearbyPlayerNames(),
            nearbyNames2,
            false
        );
        Asserts.assertEquals(player2.getPosition(), new Vec3(15, 5, 5));
    }
}
