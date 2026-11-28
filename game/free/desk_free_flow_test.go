package main

import (
	"testing"

	"goplay/data"
	"goplay/game/algo"
	"goplay/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
)

//随机牌局完整流程,验证任意牌型下三者一致
func TestSettleConsistencyRandomRounds(t *testing.T) {
	desk := newTestDesk()
	userids := []string{"dealer1", "playerA", "playerB", "playerC"}
	for round := 0; round < 3; round++ {
		players := make(map[string]*data.User)
		recs := make(map[string]*msgRecorder)
		before := make(map[string]uint32)
		for _, uid := range userids {
			p, rec := newTestPlayer(desk, uid, 10000000)
			players[uid] = p
			recs[uid] = rec
			before[uid] = p.GetCoin()
		}
		if code := desk.BeDealer("dealer1", 2, 5000000); code != pb.OK {
			t.Fatalf("BeDealer failed: %v", code)
		}
		desk.gameStartMsgL()
		//每个闲家在多个位置下注
		bets := map[string][][2]uint32{
			"playerA": {{SEAT2, 3000}, {SEAT3, 2000}},
			"playerB": {{SEAT3, 4000}, {SEAT4, 1000}},
			"playerC": {{SEAT4, 2000}, {SEAT5, 5000}},
		}
		for uid, bs := range bets {
			for _, b := range bs {
				if code := desk.ChoiceBet(uid, b[0], b[1]); code != pb.OK {
					t.Fatalf("ChoiceBet %s failed: %v", uid, code)
				}
			}
		}
		//完整随机牌局
		desk.gameOver()
		waitFor(t, "gameover broadcast", func() bool {
			return recs["playerA"].gameOverMsg() != nil
		})
		msg := recs["playerA"].gameOverMsg()
		//等待所有同步消息送达
		waitFor(t, "coin sync settled", func() bool {
			for _, uid := range userids {
				want := int32(players[uid].GetCoin()) - int32(before[uid])
				if recs[uid].coinSyncSum(uid) != want {
					return false
				}
			}
			return true
		})
		//三者一致:闲家
		for _, uid := range []string{"playerA", "playerB", "playerC"} {
			delta := int32(players[uid].GetCoin()) - int32(before[uid])
			sync := recs[uid].coinSyncSum(uid)
			if sync != delta {
				t.Errorf("round %d %s: sync %d != desk delta %d", round, uid, sync, delta)
			}
			s := findRoomScore(msg, uid)
			if s == nil {
				t.Errorf("round %d %s: missing broadcast score", round, uid)
				continue
			}
			if s.Score != delta {
				t.Errorf("round %d %s: broadcast score %d != desk delta %d", round, uid, s.Score, delta)
			}
			if s.Coin != players[uid].GetCoin() {
				t.Errorf("round %d %s: broadcast coin %d != desk coin %d", round, uid, s.Coin, players[uid].GetCoin())
			}
		}
		//庄家:位置输赢 == 金币变化 == 货币同步
		dDelta := int32(players["dealer1"].GetCoin()) - int32(before["dealer1"])
		if d := findRoomOver(msg, SEAT1); d == nil || d.Score != dDelta {
			t.Errorf("round %d dealer: seat score %+v != desk delta %d", round, d, dDelta)
		}
		if sync := recs["dealer1"].coinSyncSum("dealer1"); sync != dDelta {
			t.Errorf("round %d dealer: sync %d != desk delta %d", round, sync, dDelta)
		}
	}
}

//---------------- 目标二:下注阶段离桌 ----------------

//下注阶段离桌:下注、上庄携带、座位全部清理并退款,
//重复离桌不重复退款,离桌后再进入无残留
func TestLeaveDuringBet(t *testing.T) {
	desk := newTestDesk()
	//庄家
	newTestPlayer(desk, "dealer1", 10000000)
	if code := desk.BeDealer("dealer1", 2, 5000000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	//玩家A:坐下,上庄列表,下注
	ap, arec := newTestPlayer(desk, "playerA", 1000000)
	if code := desk.SitDown("playerA", 3, true); code != pb.OK {
		t.Fatalf("SitDown failed: %v", code)
	}
	if code := desk.BeDealer("playerA", 1, 200000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	desk.gameStartMsgL()
	if code := desk.ChoiceBet("playerA", SEAT2, 100000); code != pb.OK {
		t.Fatalf("ChoiceBet failed: %v", code)
	}
	if code := desk.ChoiceBet("playerA", SEAT4, 50000); code != pb.OK {
		t.Fatalf("ChoiceBet failed: %v", code)
	}
	//下注后金币 = 1000000 - 200000(上庄) - 150000(下注) = 650000
	if coin := ap.GetCoin(); coin != 650000 {
		t.Fatalf("playerA coin expect 650000, got %d", coin)
	}
	//离桌
	if code := desk.Leave("playerA"); code != pb.OK {
		t.Fatalf("Leave failed: %v", code)
	}
	//金币全部退回
	if coin := ap.GetCoin(); coin != 1000000 {
		t.Errorf("playerA coin expect 1000000 after leave, got %d", coin)
	}
	//下注数据清理
	if _, ok := desk.bets["playerA"]; ok {
		t.Error("bets not cleaned")
	}
	if desk.num != 0 {
		t.Errorf("desk num expect 0, got %d", desk.num)
	}
	if desk.seatBets[SEAT2] != 0 || desk.seatBets[SEAT4] != 0 {
		t.Errorf("seatBets not cleaned: %#v", desk.seatBets)
	}
	if _, ok := desk.tian["playerA"]; ok {
		t.Error("tian not cleaned")
	}
	if _, ok := desk.xuan["playerA"]; ok {
		t.Error("xuan not cleaned")
	}
	//上庄列表清理
	if len(desk.dealers) != 0 {
		t.Errorf("dealers not cleaned: %#v", desk.dealers)
	}
	//座位与玩家清理
	if _, ok := desk.seats["playerA"]; ok {
		t.Error("seat not cleaned")
	}
	if _, ok := desk.players["playerA"]; ok {
		t.Error("player not cleaned")
	}
	//离桌广播
	waitFor(t, "leave broadcast", func() bool {
		return arec.countLeaveMsg("playerA") == 1
	})
	//重复离桌:不允许,且不重复退款
	if code := desk.Leave("playerA"); code != pb.NotInRoom {
		t.Errorf("repeated Leave expect NotInRoom, got %v", code)
	}
	if coin := ap.GetCoin(); coin != 1000000 {
		t.Errorf("repeated leave refund coin expect 1000000, got %d", coin)
	}
	//离桌后再进入:无残留
	if code := desk.Enter(ap); code != pb.OK {
		t.Fatalf("re-enter failed: %v", code)
	}
	if desk.bets["playerA"] != 0 {
		t.Error("bets residue after re-enter")
	}
	if _, ok := desk.seats["playerA"]; ok {
		t.Error("seat residue after re-enter")
	}
	//可以重新坐下
	if code := desk.SitDown("playerA", 5, true); code != pb.OK {
		t.Errorf("SitDown after re-enter failed: %v", code)
	}
	//再次离桌无重复退款
	if code := desk.Leave("playerA"); code != pb.OK {
		t.Fatalf("Leave after re-enter failed: %v", code)
	}
	if coin := ap.GetCoin(); coin != 1000000 {
		t.Errorf("coin expect 1000000 after re-leave, got %d", coin)
	}
}

//---------------- 目标三:停服关桌 ----------------

//下注阶段关桌:未结算下注退回,所有玩家收到离桌通知,
//计时器停止,不再触发结算,重复关桌不重复退款
func TestCloseDeskDuringBet(t *testing.T) {
	desk := newTestDesk()
	//节点消息记录
	nodeRec := &msgRecorder{}
	oldNodePid := nodePid
	nodePid = actor.Spawn(actor.FromInstance(nodeRec))
	defer func() { nodePid = oldNodePid }()
	//庄家
	dp, drec := newTestPlayer(desk, "dealer1", 10000000)
	if code := desk.BeDealer("dealer1", 2, 5000000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	//闲家
	ap, arec := newTestPlayer(desk, "playerA", 1000000)
	bp, brec := newTestPlayer(desk, "playerB", 1000000)
	desk.gameStartMsgL()
	//下注与上庄
	if code := desk.ChoiceBet("playerA", SEAT2, 100000); code != pb.OK {
		t.Fatalf("ChoiceBet failed: %v", code)
	}
	if code := desk.ChoiceBet("playerB", SEAT3, 200000); code != pb.OK {
		t.Fatalf("ChoiceBet failed: %v", code)
	}
	if code := desk.BeDealer("playerB", 1, 150000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	//停服关桌
	desk.closeTick()
	//未结算下注退回,上庄携带退回,庄家携带退回
	if coin := ap.GetCoin(); coin != 1000000 {
		t.Errorf("playerA coin expect 1000000 after close, got %d", coin)
	}
	if coin := bp.GetCoin(); coin != 1000000 {
		t.Errorf("playerB coin expect 1000000 after close, got %d", coin)
	}
	if coin := dp.GetCoin(); coin != 10000000 {
		t.Errorf("dealer coin expect 10000000 after close, got %d", coin)
	}
	//牌桌状态清理
	if len(desk.players) != 0 || len(desk.seats) != 0 {
		t.Errorf("players/seats not cleaned: %d %d", len(desk.players), len(desk.seats))
	}
	if len(desk.bets) != 0 || desk.num != 0 {
		t.Errorf("bets not cleaned: %d %d", len(desk.bets), desk.num)
	}
	if len(desk.dealers) != 0 || desk.dealer != "" || desk.carry != 0 {
		t.Errorf("dealer not cleaned: %d %s %d", len(desk.dealers), desk.dealer, desk.carry)
	}
	if !desk.closed {
		t.Error("desk not marked closed")
	}
	//所有玩家收到离桌通知(节点与玩家两侧)
	waitFor(t, "LeaveDesk notify", func() bool {
		return nodeRec.countLeaveDesk("dealer1") == 1 &&
			nodeRec.countLeaveDesk("playerA") == 1 &&
			nodeRec.countLeaveDesk("playerB") == 1
	})
	waitFor(t, "LeaveMsg broadcast", func() bool {
		return arec.countLeaveMsg("playerA") == 1 &&
			brec.countLeaveMsg("playerB") == 1 &&
			drec.countLeaveMsg("dealer1") == 1
	})
	//关桌后计时器不再触发结算
	gameovers := arec.countGameOver()
	for i := 0; i < 5; i++ {
		desk.tickerHandler()
	}
	if desk.timer != 0 {
		t.Errorf("timer expect 0 after close, got %d", desk.timer)
	}
	if got := arec.countGameOver(); got != gameovers {
		t.Errorf("gameover triggered after close: %d != %d", got, gameovers)
	}
	//重复关桌:不重复退款,不重复通知
	desk.closeTick()
	if coin := ap.GetCoin(); coin != 1000000 {
		t.Errorf("repeated close refund coin expect 1000000, got %d", coin)
	}
	if n := nodeRec.countLeaveDesk("playerA"); n != 1 {
		t.Errorf("repeated close notify expect 1, got %d", n)
	}
}

//---------------- 牌型与倍数回归 ----------------

//牌型计算行为不变
func TestAlgoHandsRegression(t *testing.T) {
	cases := []struct {
		name  string
		cards []uint32
		want  uint32
	}{
		{"niu8", handDealerNiu8, algo.Niu8},
		{"none", handSeat2None, algo.HgihCard},
		{"niuniu", handSeat3NiuNiu, algo.NiuNiu},
		{"niu5", handSeat4Niu5, algo.Niu5},
		{"tiny", handSeat5Tiny, algo.FiveTiny},
	}
	for _, c := range cases {
		cs := make([]uint32, len(c.cards))
		copy(cs, c.cards)
		if got := algo.Algo(cs); got != c.want {
			t.Errorf("%s: Algo expect %d, got %d", c.name, c.want, got)
		}
	}
}

//倍数计算行为不变
func TestMultipleRegression(t *testing.T) {
	cases := []struct {
		val  uint32
		want uint32
	}{
		{algo.HgihCard, 1},
		{algo.Niu1, 1},
		{algo.Niu6, 1},
		{algo.Niu7, 2},
		{algo.Niu8, 2},
		{algo.Niu9, 2},
		{algo.NiuNiu, 3},
		{algo.FourFlower, 4},
		{algo.FiveFlower, 4},
		{algo.Bomb, 5},
		{algo.FiveTiny, 6},
	}
	for _, c := range cases {
		if got := algo.Multiple(c.val); got != c.want {
			t.Errorf("Multiple(%d) expect %d, got %d", c.val, c.want, got)
		}
	}
}

//胜负倍数行为不变:庄家赢为正,输为负,同点比单张花色
func TestMulitiRegression(t *testing.T) {
	//庄家牛8 vs 各位置
	if got := muliti(algo.Niu8, algo.HgihCard, handDealerNiu8, handSeat2None); got != 2 {
		t.Errorf("muliti niu8 vs none expect 2, got %d", got)
	}
	if got := muliti(algo.Niu8, algo.NiuNiu, handDealerNiu8, handSeat3NiuNiu); got != -3 {
		t.Errorf("muliti niu8 vs niuniu expect -3, got %d", got)
	}
	if got := muliti(algo.Niu8, algo.Niu5, handDealerNiu8, handSeat4Niu5); got != 2 {
		t.Errorf("muliti niu8 vs niu5 expect 2, got %d", got)
	}
	if got := muliti(algo.Niu8, algo.FiveTiny, handDealerNiu8, handSeat5Tiny); got != -6 {
		t.Errorf("muliti niu8 vs tiny expect -6, got %d", got)
	}
	//同牛牛比单张:黑桃K > 红桃K
	cs1 := []uint32{0x4d, 0x1a, 0x2a, 0x3a, 0x1b}
	cs2 := []uint32{0x3d, 0x1a, 0x2a, 0x3a, 0x1b}
	if got := muliti(algo.NiuNiu, algo.NiuNiu, cs1, cs2); got != 3 {
		t.Errorf("muliti tie spade-K expect 3, got %d", got)
	}
	if got := muliti(algo.NiuNiu, algo.NiuNiu, cs2, cs1); got != -3 {
		t.Errorf("muliti tie heart-K expect -3, got %d", got)
	}
}
