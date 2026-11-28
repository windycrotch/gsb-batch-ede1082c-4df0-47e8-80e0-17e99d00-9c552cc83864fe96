package main

import (
	"sync"
	"testing"
	"time"

	"goplay/data"
	"goplay/game/config"
	"goplay/pb"

	"github.com/AsynkronIT/protoactor-go/actor"
)

//---------------- 测试辅助 ----------------

//消息记录actor,记录牌桌广播与货币同步消息
type msgRecorder struct {
	mu   sync.Mutex
	msgs []interface{}
}

func (r *msgRecorder) Receive(ctx actor.Context) {
	switch ctx.Message().(type) {
	case *actor.Started, *actor.Stopping, *actor.Stopped, *actor.Restarting:
		return
	}
	r.mu.Lock()
	r.msgs = append(r.msgs, ctx.Message())
	r.mu.Unlock()
}

func (r *msgRecorder) snapshot() []interface{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]interface{}, len(r.msgs))
	copy(out, r.msgs)
	return out
}

//指定用户的货币变更同步总量
func (r *msgRecorder) coinSyncSum(userid string) int32 {
	var sum int32
	for _, m := range r.snapshot() {
		if v, ok := m.(*pb.ChangeCurrency); ok && v.Userid == userid {
			sum += v.Coin
		}
	}
	return sum
}

//最近一条结算广播
func (r *msgRecorder) gameOverMsg() *pb.SFreeGameover {
	var out *pb.SFreeGameover
	for _, m := range r.snapshot() {
		if v, ok := m.(*pb.SFreeGameover); ok {
			out = v
		}
	}
	return out
}

func (r *msgRecorder) countLeaveDesk(userid string) int {
	var n int
	for _, m := range r.snapshot() {
		if v, ok := m.(*pb.LeaveDesk); ok && v.Userid == userid {
			n++
		}
	}
	return n
}

func (r *msgRecorder) countLeaveMsg(userid string) int {
	var n int
	for _, m := range r.snapshot() {
		if v, ok := m.(*pb.SLeave); ok && v.Userid == userid {
			n++
		}
	}
	return n
}

func (r *msgRecorder) countGameOver() int {
	var n int
	for _, m := range r.snapshot() {
		if _, ok := m.(*pb.SFreeGameover); ok {
			n++
		}
	}
	return n
}

//等待条件满足,用于等待actor消息异步送达
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func newTestDesk() *DeskFree {
	deskData := &data.DeskData{
		Rid:   "test-desk-1",
		Rtype: data.ROOM_FREE,
		Count: 100,
	}
	return NewDeskFree(deskData)
}

//新建测试玩家并注册消息记录actor
func newTestPlayer(desk *DeskFree, userid string, coin uint32) (*data.User, *msgRecorder) {
	p := &data.User{
		Userid:   userid,
		Nickname: userid,
		Coin:     coin,
	}
	rec := &msgRecorder{}
	pid := actor.Spawn(actor.FromInstance(rec))
	desk.players[userid] = p
	desk.pids[userid] = pid
	desk.router[pid.String()] = userid
	return p, rec
}

//测试用固定手牌
var (
	//庄家 牛8 (10,J,Q,3,5)
	handDealerNiu8 = []uint32{0x1a, 0x1b, 0x1c, 0x13, 0x15}
	//天 无牛 (4,6,8,9,2)
	handSeat2None = []uint32{0x24, 0x26, 0x28, 0x29, 0x22}
	//地 牛牛 (10,10,J,J,J)
	handSeat3NiuNiu = []uint32{0x3a, 0x4a, 0x2b, 0x3b, 0x4b}
	//玄 牛5 (2,3,5,9,6)
	handSeat4Niu5 = []uint32{0x32, 0x33, 0x25, 0x39, 0x16}
	//黄 五小 (A,A,A,2,3)
	handSeat5Tiny = []uint32{0x11, 0x31, 0x41, 0x12, 0x23}
)

func setTestHands(desk *DeskFree) {
	desk.handCards[SEAT1] = handDealerNiu8
	desk.handCards[SEAT2] = handSeat2None
	desk.handCards[SEAT3] = handSeat3NiuNiu
	desk.handCards[SEAT4] = handSeat4Niu5
	desk.handCards[SEAT5] = handSeat5Tiny
}

func TestMain(m *testing.M) {
	//初始化配置缓存,避免空指针
	config.InitEnv2()
	m.Run()
}

//从结算广播中取玩家总分记录
func findRoomScore(msg *pb.SFreeGameover, userid string) *pb.RoomScore {
	for _, v := range msg.List {
		if v.Userid == userid {
			return v
		}
	}
	return nil
}

//从结算广播中取位置记录
func findRoomOver(msg *pb.SFreeGameover, seat uint32) *pb.FreeRoomOver {
	for _, v := range msg.Data {
		if v.Seat == seat {
			return v
		}
	}
	return nil
}

//---------------- 目标一:结算一致性 ----------------

//庄家携带充足时,闲家有输有赢,
//牌桌内金币变化 == 结算广播 == 货币变更同步
func TestSettleConsistency(t *testing.T) {
	desk := newTestDesk()
	//庄家
	dp, drec := newTestPlayer(desk, "dealer1", 10000000)
	if code := desk.BeDealer("dealer1", 2, 5000000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	//闲家
	ap, arec := newTestPlayer(desk, "playerA", 1000000)
	bp, brec := newTestPlayer(desk, "playerB", 1000000)
	//进入下注阶段
	desk.gameStartMsgL()
	if desk.state != STATE_FREE_BET {
		t.Fatalf("expect BET state, got %d", desk.state)
	}
	//下注
	for _, b := range []struct {
		userid string
		seat   uint32
		num    uint32
	}{
		{"playerA", SEAT2, 100000},
		{"playerA", SEAT3, 50000},
		{"playerB", SEAT2, 200000},
		{"playerB", SEAT5, 30000},
	} {
		if code := desk.ChoiceBet(b.userid, b.seat, b.num); code != pb.OK {
			t.Fatalf("ChoiceBet %s failed: %v", b.userid, code)
		}
	}
	//固定手牌结算
	setTestHands(desk)
	desk.settle()
	//等待广播与同步消息送达
	waitFor(t, "gameover broadcast", func() bool {
		return arec.gameOverMsg() != nil
	})
	//牌型确认:庄家牛8,天无牛,地牛牛,玄牛5,黄五小
	//倍数: 天+2 地-3 玄+2(庄家赢按庄家牌型算) 黄-6
	//玩家A: 天输100000+100000, 地赢150000,抽成后得190000
	//  净输赢 = -200000 + 140000 = -60000
	if coin := ap.GetCoin(); coin != 940000 {
		t.Errorf("playerA coin expect 940000, got %d", coin)
	}
	//玩家B: 天输200000+200000, 黄赢180000,抽成后得199500
	//  净输赢 = -400000 + 169500 = -230500
	if coin := bp.GetCoin(); coin != 769500 {
		t.Errorf("playerB coin expect 769500, got %d", coin)
	}
	//结算广播
	msg := arec.gameOverMsg()
	if msg == nil {
		t.Fatal("no gameover message")
	}
	//庄家携带 = 5000000 + 570000(赢) - 330000(赔) = 5240000
	if msg.Coin != 5240000 {
		t.Errorf("dealer carry expect 5240000, got %d", msg.Coin)
	}
	//广播中的玩家输赢
	sa := findRoomScore(msg, "playerA")
	if sa == nil || sa.Score != -60000 {
		t.Errorf("playerA broadcast score expect -60000, got %+v", sa)
	}
	if sa != nil && sa.Coin != 940000 {
		t.Errorf("playerA broadcast coin expect 940000, got %d", sa.Coin)
	}
	sb := findRoomScore(msg, "playerB")
	if sb == nil || sb.Score != -230500 {
		t.Errorf("playerB broadcast score expect -230500, got %+v", sb)
	}
	if sb != nil && sb.Coin != 769500 {
		t.Errorf("playerB broadcast coin expect 769500, got %d", sb.Coin)
	}
	//庄家位置输赢 = 570000 - 330000 = 240000
	if d := findRoomOver(msg, SEAT1); d == nil || d.Score != 240000 {
		t.Errorf("dealer seat score expect 240000, got %+v", d)
	}
	//三者一致:牌桌金币变化 == 广播 == 货币同步
	waitFor(t, "coin sync", func() bool {
		return arec.coinSyncSum("playerA") == -60000 &&
			brec.coinSyncSum("playerB") == -230500
	})
	if delta := int32(ap.GetCoin()) - 1000000; delta != -60000 {
		t.Errorf("playerA desk coin delta expect -60000, got %d", delta)
	}
	if delta := int32(bp.GetCoin()) - 1000000; delta != -230500 {
		t.Errorf("playerB desk coin delta expect -230500, got %d", delta)
	}
	//庄家:结算后离线清理时下庄返还携带,净赢240000
	waitFor(t, "dealer coin sync", func() bool {
		return drec.coinSyncSum("dealer1") == 240000
	})
	if coin := dp.GetCoin(); coin != 10240000 {
		t.Errorf("dealer coin expect 10240000, got %d", coin)
	}
}

//庄家携带不足赔付时,按比例分配,剩余下注额退回,
//不能让玩家既拿不到赔付又损失本金
func TestSettleInsufficientCarry(t *testing.T) {
	desk := newTestDesk()
	//庄家携带仅100000
	dp, drec := newTestPlayer(desk, "dealer1", 1000000)
	if code := desk.BeDealer("dealer1", 2, 100000); code != pb.OK {
		t.Fatalf("BeDealer failed: %v", code)
	}
	ap, arec := newTestPlayer(desk, "playerA", 1000000)
	bp, brec := newTestPlayer(desk, "playerB", 1000000)
	desk.gameStartMsgL()
	//全部下注五小位置(6倍),总赔付 25000*6=150000 > 携带100000
	if code := desk.ChoiceBet("playerA", SEAT5, 15000); code != pb.OK {
		t.Fatalf("ChoiceBet playerA failed: %v", code)
	}
	if code := desk.ChoiceBet("playerB", SEAT5, 10000); code != pb.OK {
		t.Fatalf("ChoiceBet playerB failed: %v", code)
	}
	setTestHands(desk)
	desk.settle()
	waitFor(t, "gameover broadcast", func() bool {
		return arec.gameOverMsg() != nil
	})
	//按比例分配:位置分得 150000*100000/150000 = 100000
	//玩家A分得 15000*100000/25000 = 60000,抽成3000,净得57000,并退回本金15000
	//玩家B分得 10000*100000/25000 = 40000,抽成2000,净得38000,并退回本金10000
	if coin := ap.GetCoin(); coin != 1057000 {
		t.Errorf("playerA coin expect 1057000, got %d", coin)
	}
	if coin := bp.GetCoin(); coin != 1038000 {
		t.Errorf("playerB coin expect 1038000, got %d", coin)
	}
	//本金必须全部退回:结算后金币不小于下注前
	if ap.GetCoin() < 1000000 {
		t.Errorf("playerA principal not refunded: %d", ap.GetCoin())
	}
	if bp.GetCoin() < 1000000 {
		t.Errorf("playerB principal not refunded: %d", bp.GetCoin())
	}
	//庄家携带全部用于赔付
	if desk.carry != 0 {
		t.Errorf("dealer carry expect 0, got %d", desk.carry)
	}
	msg := arec.gameOverMsg()
	if msg == nil {
		t.Fatal("no gameover message")
	}
	if msg.Coin != 0 {
		t.Errorf("broadcast dealer carry expect 0, got %d", msg.Coin)
	}
	//广播输赢 = 净赔付(不含退回本金)
	sa := findRoomScore(msg, "playerA")
	if sa == nil || sa.Score != 57000 {
		t.Errorf("playerA broadcast score expect 57000, got %+v", sa)
	}
	sb := findRoomScore(msg, "playerB")
	if sb == nil || sb.Score != 38000 {
		t.Errorf("playerB broadcast score expect 38000, got %+v", sb)
	}
	//庄家位置输赢 = -100000
	if d := findRoomOver(msg, SEAT1); d == nil || d.Score != -100000 {
		t.Errorf("dealer seat score expect -100000, got %+v", d)
	}
	//三者一致
	waitFor(t, "coin sync", func() bool {
		return arec.coinSyncSum("playerA") == 57000 &&
			brec.coinSyncSum("playerB") == 38000
	})
	if delta := int32(ap.GetCoin()) - 1000000; delta != 57000 {
		t.Errorf("playerA desk coin delta expect 57000, got %d", delta)
	}
	if delta := int32(bp.GetCoin()) - 1000000; delta != 38000 {
		t.Errorf("playerB desk coin delta expect 38000, got %d", delta)
	}
	//庄家净赔100000
	waitFor(t, "dealer coin sync", func() bool {
		return drec.coinSyncSum("dealer1") == -100000
	})
	if coin := dp.GetCoin(); coin != 900000 {
		t.Errorf("dealer coin expect 900000, got %d", coin)
	}
}
