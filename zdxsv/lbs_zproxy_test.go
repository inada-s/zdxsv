package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"
)

// zproxyAPI is the lobby API as zproxy reaches it: through the reverse proxy on the lobby
// host, from ip.
type zproxyAPI struct {
	h  *APIHandler
	ip string
}

func newZproxyAPI(app *Lbs) *zproxyAPI {
	return &zproxyAPI{h: &APIHandler{RegisterProxy: app.RegisterProxy, BattleInfo: app.BattleInfo}, ip: "127.0.0.1"}
}

func (z *zproxyAPI) call(t *testing.T, path string, req, res any) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	r.RemoteAddr = "127.0.0.1:50000"
	r.Header.Set("X-Forwarded-For", z.ip)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	z.h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), res); err != nil {
		t.Fatal(err)
	}
}

func (z *zproxyAPI) register(t *testing.T, req *RegisterProxyRequest) *RegisterProxyResponse {
	t.Helper()
	res := new(RegisterProxyResponse)
	z.call(t, RegisterProxyPath, req, res)
	return res
}

func (z *zproxyAPI) battleInfo(t *testing.T, sessionID string) *BattleInfoResponse {
	t.Helper()
	res := new(BattleInfoResponse)
	z.call(t, BattleInfoPath, &BattleInfoRequest{SessionID: sessionID}, res)
	return res
}

func findUser(users []ZproxyUser, userID string) *ZproxyUser {
	for i := range users {
		if users[i].UserID == userID {
			return &users[i]
		}
	}
	return nil
}

// TestZproxyAPIFlow is what zproxy does: register while its user is in a
// lobby, then ask for the battle once the user went to the battle server.
func TestZproxyAPIFlow(t *testing.T) {
	conn := UseTestDB(t)
	if _, err := conn.Exec(`INSERT INTO m_lobby_setting (platform, no, start, explain, rule_id, hack) VALUES ('console', 2, '1v1', '', '', '')`); err != nil {
		t.Fatal(err)
	}
	addr, app := startLobbyApp(t, NewMcs())
	api := newZproxyAPI(app)
	app.proxyLimit = &ipLimiter{window: time.Hour, perIP: 1000}

	type player struct {
		c      *testClient
		ac     *testLogin
		userID string
	}
	sides := []byte{byte(EntryAeug), byte(EntryTitans)}
	var players []*player
	for i := range sides {
		p := &player{ac: registerAccount(t), c: dialLobby(t, addr)}
		p.userID, _, _ = p.c.login(p.ac, "******", fmt.Sprintf("pilot%d", i))
		if a := p.c.ask(0x6305, u16(2)); a.Status != StatusSuccess {
			t.Fatalf("EnterLobby status %x", a.Status)
		}
		players = append(players, p)
	}
	p0, p1 := players[0], players[1]

	good := RegisterProxyRequest{
		CurrentVersion: requiredVersion,
		UserID:         p0.userID,
		LocalIP:        net.IPv4(192, 168, 0, 10),
		Port:           9000,
		UDPAddrs:       []string{"192.168.0.10:9000", "127.0.0.1:9000"},
	}
	rejected := []struct {
		name string
		edit func(*RegisterProxyRequest)
		msg  string
	}{
		{"old version", func(r *RegisterProxyRequest) { r.CurrentVersion = requiredVersion - 1 }, "プロキシソフトのバージョンが古いです"},
		{"no UDP address", func(r *RegisterProxyRequest) { r.UDPAddrs = nil }, "UDPアドレスが取得できていません"},
		{"no local IP", func(r *RegisterProxyRequest) { r.LocalIP = nil }, "無効なローカルIPアドレスです"},
		{"IPv6 local IP", func(r *RegisterProxyRequest) { r.LocalIP = net.ParseIP("fe80::1") }, "無効なローカルIPアドレスです"},
		{"user not in lobby", func(r *RegisterProxyRequest) { r.UserID = "NOUSER" }, "ロビーにユーザが見つかりません"},
		{"public local IP", func(r *RegisterProxyRequest) { r.LocalIP = net.IPv4(198, 51, 100, 7) }, "無効なローカルIPアドレスです"},
		{"malformed UDP addresses", func(r *RegisterProxyRequest) {
			r.UDPAddrs = []string{"127.0.0.1:0", "127.0.0.1", "127.0.0.1:65536", "[::1]:9000", "host:9000"}
		}, "UDPアドレスが取得できていません"},
	}
	for _, h := range []struct {
		key, value string
		code       int
	}{
		{"Origin", "https://example.com", http.StatusForbidden},
		{"Sec-Fetch-Mode", "no-cors", http.StatusForbidden},
		{"Content-Type", "text/plain", http.StatusUnsupportedMediaType},
	} {
		body, _ := json.Marshal(good)
		r := httptest.NewRequest(http.MethodPost, RegisterProxyPath, bytes.NewReader(body))
		r.RemoteAddr = "127.0.0.1:50000"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(h.key, h.value)
		w := httptest.NewRecorder()
		api.h.ServeHTTP(w, r)
		if w.Code != h.code {
			t.Errorf("register with %s: %s: %d", h.key, h.value, w.Code)
		}
	}
	for _, c := range rejected {
		req := good
		c.edit(&req)
		res := api.register(t, &req)
		if res.Result || res.Message != c.msg || res.SessionID != "" {
			t.Errorf("%s: %+v", c.name, res)
		}
	}

	res := api.register(t, &good)
	if !res.Result || res.UserID != p0.userID || res.SessionID != p0.ac.SessionID || len(res.LobbyUsers) != 2 {
		t.Fatalf("register: %+v", res)
	}
	if u := findUser(res.LobbyUsers, p0.userID); u == nil || !u.UDP || !reflect.DeepEqual(u.UDPAddrs, good.UDPAddrs) || u.Name != "pilot0" {
		t.Errorf("registered user %+v", u)
	}
	if u := findUser(res.LobbyUsers, p1.userID); u == nil || u.UDP || len(u.UDPAddrs) != 0 {
		t.Errorf("unregistered user %+v", u)
	}
	auto := good
	auto.UserID = "_AUTO_"
	if res := api.register(t, &auto); res.Result || res.Message != "同じIPアドレスのユーザが複数います. -userid でユーザIDを指定してください" {
		t.Errorf("register _AUTO_ with two users on the host: %+v", res)
	}
	// A pong's address names the user whose zproxy registered it.
	second := good
	second.UserID = p1.userID
	second.LocalIP = net.IPv4(192, 168, 0, 11)
	second.UDPAddrs = []string{"192.168.0.11:9001", "127.0.0.1:9001"}
	second.P2PConnected = map[string]struct{}{"127.0.0.1:9000": {}, "198.51.100.7:9000": {}}
	if res := api.register(t, &second); !res.Result || res.UserID != p1.userID {
		t.Fatalf("register second: %+v", res)
	}
	app.Locked(func(app *Lbs) {
		if got := app.users[p1.userID].proxyP2PConnected; !reflect.DeepEqual(got, map[string]struct{}{p0.userID: {}}) {
			t.Errorf("p2p connected %v", got)
		}
	})
	far := newZproxyAPI(app)
	for _, c := range []struct{ ip, userID, msg string }{
		{"203.0.113.9", "_AUTO_", "ロビーにユーザが見つかりません"},
		{"203.0.113.9", "NOUSER", "ロビーにユーザが見つかりません"},
		{"203.0.113.9", p0.userID, "ユーザは別のIPアドレスからロビーに接続しています. PS2と同じネットワークでプロキシを起動してください. PCでVPNを使っている場合はVPNを切ってください"},
		{"2001:db8::1", "_AUTO_", "無効なグローバルIPアドレスです"},
	} {
		far.ip = c.ip
		req := good
		req.UserID = c.userID
		req.UDPAddrs = []string{"198.51.100.9:9000"}
		if res := far.register(t, &req); res.Result || res.Message != c.msg || res.SessionID != "" {
			t.Errorf("register %s from %s: %+v", c.userID, c.ip, res)
		}
	}
	if u := findUser(api.register(t, &second).LobbyUsers, p0.userID); u == nil || !reflect.DeepEqual(u.UDPAddrs, good.UDPAddrs) {
		t.Errorf("registration from another host changed the user's zproxy: %+v", u)
	}
	// Behind a NAT whose UDP public IP is not its HTTP one.
	stun := good
	stun.UDPAddrs = []string{"192.168.0.10:9000", "198.51.100.7:9000"}
	if res := api.register(t, &stun); !res.Result || res.UserID != p0.userID {
		t.Fatalf("register with a STUN address at another IP: %+v", res)
	}
	if u := findUser(api.register(t, &second).LobbyUsers, p0.userID); u == nil || !reflect.DeepEqual(u.UDPAddrs, stun.UDPAddrs) {
		t.Errorf("STUN address seen from the host: %+v", u)
	}
	flood := second
	flood.P2PConnected = map[string]struct{}{}
	for i := 0; i <= maxProxyP2PConnected; i++ {
		flood.P2PConnected[fmt.Sprintf("198.51.100.%d:%d", i%256, 9000+i)] = struct{}{}
	}
	if res := api.register(t, &flood); res.Result || res.Message != "P2P接続情報が多すぎます" {
		t.Errorf("register with %d p2p entries: %+v", len(flood.P2PConnected), res)
	}
	app.proxyLimit = &ipLimiter{window: time.Hour, perIP: proxyRegistersPerIP}
	far.ip = "203.0.113.11"
	for i := 0; i < proxyRegistersPerIP; i++ {
		if res := far.register(t, &auto); res.Message != "ロビーにユーザが見つかりません" {
			t.Fatalf("register %d from one IP: %+v", i, res)
		}
	}
	if res := far.register(t, &auto); res.Result || res.Message != "登録要求が多すぎます. しばらく待ってください" {
		t.Errorf("register over the limit: %+v", res)
	}

	st := app.Status()
	if len(st.LobbyUsers) != 2 || len(st.Battles) != 0 || st.LobbyUsers[0].LobbyID != 2 || st.LobbyUsers[1].LobbyID != 2 {
		t.Errorf("status in lobby: %+v", st)
	}
	if res := api.battleInfo(t, p0.ac.SessionID); res.Result {
		t.Errorf("battle info before the battle: %+v", res)
	}

	for i, p := range players {
		p.c.ask(0x640E, []byte{sides[i]})
	}
	for _, p := range players {
		p.c.expect(0x6910, CategoryNotice)
	}
	for _, p := range players {
		p.c.ask(0x6002, nil)
	}

	for _, p := range players {
		res := api.battleInfo(t, p.ac.SessionID)
		if !res.Result || !res.BattleIP.Equal(net.IPv4(127, 0, 0, 2)) || res.Port != 8210 || res.IsTest || len(res.Users) != 2 {
			t.Fatalf("battle info: %+v", res)
		}
		if u := findUser(res.Users, p0.userID); u == nil || u.Name != "pilot0" {
			t.Errorf("battle user %+v", u)
		}
	}
	for _, sid := range []string{"", "999999999"} {
		if res := api.battleInfo(t, sid); res.Result {
			t.Errorf("battle info for session %q: %+v", sid, res)
		}
	}
	app.battleInfoLimit = &ipLimiter{window: time.Hour, perIP: proxyBattleInfosPerIP}
	for i := 0; i < proxyBattleInfosPerIP; i++ {
		if res := far.battleInfo(t, fmt.Sprint(1000000+i)); res.Message != "対戦情報が見つかりません." {
			t.Fatalf("battle info %d from one IP: %+v", i, res)
		}
	}
	if res := far.battleInfo(t, p0.ac.SessionID); res.Result || res.Message != "要求が多すぎます. しばらく待ってください" {
		t.Errorf("battle info over the limit: %+v", res)
	}
	if res := api.battleInfo(t, p0.ac.SessionID); !res.Result {
		t.Errorf("battle info from another IP while one is limited: %+v", res)
	}

	st = app.Status()
	if len(st.LobbyUsers) != 0 || len(st.Battles) != 1 {
		t.Fatalf("status in battle: %+v", st)
	}
	if b := st.Battles[0]; len(b.Users) != 2 || b.Users[0].LobbyID != 2 || !reflect.DeepEqual(b.AeugIDs, []string{p0.userID}) || !reflect.DeepEqual(b.TitansIDs, []string{p1.userID}) {
		t.Errorf("status battle %+v", b)
	}

	// The user left the lobby for the battle.
	if res := api.register(t, &good); res.Result {
		t.Errorf("register after GotoBattle: %+v", res)
	}
}

func TestStatusPlatform(t *testing.T) {
	app := NewLbs()
	ps2 := &LbsPeer{Platform: PlatformConsole}
	ps2.UserID = "AAAAAA"
	emu := &LbsPeer{Platform: PlatformEmu}
	emu.UserID = "BBBBBB"
	app.users["SAAAAAA"] = ps2
	app.users["SBBBBBB"] = emu
	b := NewBattle(PlatformEmu, 0)
	b.Users = append(b.Users, LbsUser{DBUser: DBUser{UserID: "CCCCCC", SessionID: "SCCCCCC"}})
	app.battles["SCCCCCC"] = b

	res := app.status()
	got := map[string]string{}
	for _, u := range res.LobbyUsers {
		got[u.UserID] = u.Platform
	}
	if got["AAAAAA"] != PlatformConsole || got["BBBBBB"] != PlatformEmu {
		t.Errorf("lobby platforms %v", got)
	}
	if u := res.LobbyUsers[0]; u.LobbyID != 0 {
		t.Errorf("user in no lobby: lobby %d", u.LobbyID)
	}
	if len(res.Battles) != 1 || res.Battles[0].Platform != PlatformEmu ||
		len(res.Battles[0].Users) != 1 || res.Battles[0].Users[0].Platform != PlatformEmu {
		t.Errorf("battles %+v", res.Battles)
	}
}

// testdata/zproxy_api.json is also decoded by zproxy's copy of these types (zproxy/), so
// both sides read and write the same keys.
func TestZproxyAPIKeys(t *testing.T) {
	raw, err := os.ReadFile("testdata/zproxy_api.json")
	if err != nil {
		t.Fatal(err)
	}
	var bodies map[string]json.RawMessage
	if err := json.Unmarshal(raw, &bodies); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]any{
		"RegisterProxyRequest":  &RegisterProxyRequest{},
		"RegisterProxyResponse": &RegisterProxyResponse{},
		"BattleInfoRequest":     &BattleInfoRequest{},
		"BattleInfoResponse":    &BattleInfoResponse{},
	} {
		dec := json.NewDecoder(bytes.NewReader(bodies[name]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		out, _ := json.Marshal(v)
		var want, got any
		json.Unmarshal(bodies[name], &want)
		json.Unmarshal(out, &got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s re-encodes to\n%s\nwant\n%s", name, out, bodies[name])
		}
	}
}
