// SPDX-License-Identifier: AGPL-3.0-or-later

package chatworkweb

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// Results below follow docs/chatwork-web-capture.md, with IDs sent the way
// PHP may send them: some as strings, some as numbers.

func TestFlexibleTypes(t *testing.T) {
	var v struct {
		A, B, C Str
		D, E, F Int
		G, H, I Bool
		J       Map[Int]
		K, L    Keys
	}
	err := json.Unmarshal([]byte(`{"A":"x","B":17000000000000001,"C":null,
		"D":"12","E":3,"F":true,"G":1,"H":"0","I":{"9":1},
		"J":[],"K":{"5":1,"3":1},"L":[7,"8"]}`), &v)
	if err != nil {
		t.Fatal(err)
	}
	if v.A != "x" || v.B != "17000000000000001" || v.C != "" || v.D != 12 || v.E != 3 || v.F != 1 ||
		!bool(v.G) || bool(v.H) || !bool(v.I) || v.J != nil || !reflect.DeepEqual(v.K, Keys{"3", "5"}) || !reflect.DeepEqual(v.L, Keys{"7", "8"}) {
		t.Errorf("unexpected decode %+v", v)
	}
}

func TestInitLoad(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.commands["init_load"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if q := r.URL.Query(); q.Get("rid") != "0" || q.Get("with_unconnected_in_organization") != "1" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		return json.RawMessage(`{
		  "room_dat":{"1001":{"mid":"77","r":3,"s":1,"mute":0,"tp":3,"c":3,"f":0,"t":0,"lt":"1733200000","m":{"4242":2}},
		              "1002":{"n":"Team","tp":1,"c":"10","r":"8","mn":1,"lt":1733200100,"ic":5,"m":{"4242":1,"5151":2}}},
		  "contact_dat":{"4242":{"aid":"4242","nm":"Me","cwid":null,"onm":"","av":"me.png","is_deleted":false,"mrid":"1001","rid":"1001"},
		                 "5151":{"aid":5151,"name":"Bob","orgname":"Org","avid":"","is_deleted":0,"rid":1003}},
		  "last_id":"123456_7890",
		  "pusher":{"key":"pk","channel_name":"private-channel-4242","event_name":"_update","cluster":"chatwork"},
		  "reaction_types":[{"type":"roger","caption":"Roger","status":"enable"}]
		}`), ""
	}
	init, err := client.InitLoad(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if init.LastID != "123456_7890" || init.Pusher.ChannelName != "private-channel-4242" || init.Pusher.Cluster != "chatwork" {
		t.Errorf("unexpected init %+v", init)
	}
	team := init.Rooms["1002"].Room()
	if team.Name == nil || *team.Name != "Team" || team.Type != RoomTypeGroup || team.Unread() != 2 || team.LastUpdate != 1733200100 ||
		team.Members["5151"] != RoleMember || RoomIconURL("https://cdn", team.Icon) != "https://cdn/icon/ico_event.png" {
		t.Errorf("unexpected room %+v", team)
	}
	my := init.Rooms["1001"].Room()
	if my.Name != nil || my.Type != RoomTypeMy || my.LastUpdate != 1733200000 || my.Unread() != 0 {
		t.Errorf("unexpected my chat %+v", my)
	}
	me, bob := init.Contacts["4242"], init.Contacts["5151"]
	if me.Name() != "Me" || me.ChatworkID != "" || me.MyChatRoomID != "1001" || me.AvatarURL("https://cdn") != "https://cdn/avatar/me.png" {
		t.Errorf("unexpected self %+v", me)
	}
	if bob.Name() != "Bob" || bob.OrgName() != "Org" || bob.DirectRoomID != "1003" || bob.AvatarURL("https://cdn") != "https://cdn/avatar/ico_default_red.png" {
		t.Errorf("unexpected contact %+v", bob)
	}
}

func TestGetUpdate(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.commands["get_update"] = func(r *http.Request, pdata map[string]any) (any, string) {
		q := r.URL.Query()
		if q.Get("account_id") != "4242" || q.Get("last_id") != "123456_7890" || q.Get("ver") != "1.80a" || q.Get("new") != "1" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		return json.RawMessage(`{"update_info":{"num":5,
		  "room":{"1001":{"p":1,"i":1,"lt":"1733200200"},"1002":{"ce":{"900":1}},"1003":{"cd":{"901":1}},"1004":{"reaction":{"902":1}},"1005":{"rd":1}},
		  "account":{"a":{"5151":1}},"contact":{"l":1,"a":[6161]},"category":{},"team":false,"announce_room":{}},
		  "last_id":"123456_7891","announce_id":443}`), ""
	}
	update, err := client.GetUpdate(context.Background(), "123456_7890")
	if err != nil {
		t.Fatal(err)
	}
	rooms := update.Info.Rooms
	if update.LastID != "123456_7891" || !bool(rooms["1001"].Info) || !bool(rooms["1001"].Personal) || rooms["1001"].LastUpdate != 1733200200 ||
		!reflect.DeepEqual(rooms["1002"].Edited, Keys{"900"}) || !reflect.DeepEqual(rooms["1003"].Deleted, Keys{"901"}) ||
		!reflect.DeepEqual(rooms["1004"].Reacted, Keys{"902"}) || !bool(rooms["1005"].Removed) || bool(rooms["1002"].Info) {
		t.Errorf("unexpected update %+v", update)
	}
	if !reflect.DeepEqual(update.Info.Account.Changed, Keys{"5151"}) || !bool(update.Info.Contact.ListChanged) {
		t.Errorf("unexpected account update %+v", update.Info)
	}

	// Nothing new: empty maps may come as lists.
	fc.commands["get_update"] = func(*http.Request, map[string]any) (any, string) {
		return json.RawMessage(`{"update_info":{"num":0,"room":[],"account":[],"contact":[],"team":false},"last_id":"123456_7891"}`), ""
	}
	if update, err = client.GetUpdate(context.Background(), "123456_7891"); err != nil || len(update.Info.Rooms) != 0 {
		t.Errorf("unexpected empty update %+v %v", update, err)
	}
}

func TestGetRoomInfo(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.commands["get_room_info"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if q := r.URL.Query(); q.Get("rid") != "0" || q.Get("load_file_version") != "2" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		got, _ := json.Marshal(pdata)
		want := `{"d":[],"i":{"1001":{"c":4,"force_ignore_files":1,"l":"900","t":1733200000,"u":0},"1002":{"c":1,"force_ignore_files":1,"get_unread":1,"l":"","t":0,"u":2}},"m":["1002"],"p":["1001"],"t":{},"team":[],"type":""}`
		if string(got) != want {
			t.Errorf("unexpected pdata\n got %s\nwant %s", got, want)
		}
		return json.RawMessage(`{"room_dat":{"1001":{"r":5,"c":5,"lt":"1733200300",
		  "chat_list":[{"id":"901","aid":"4242","msg":"caption[info][title][dtext:file_uploaded][/title][preview id=55 ht=113][download:55]a.jpg[/download][/info]",
		    "type":"upload_message_type","tm":"1733200300","utm":0,"index":5,"reactions":[]}],
		  "message_limit_dat":{"unbrowsable_message_list":[]},
		  "file_list":[{"id":"55","aid":"4242","rid":"1001","cid":"901","fz":"2048","fn":"a.jpg","tm":"1733200300","st":"open"}],"file_num":1}}}`), ""
	}
	rooms, err := client.GetRoomInfo(context.Background(), RoomInfoRequest{
		Info: map[string]RoomCursor{
			"1001": {MessageNum: 4, LastMessageID: "900", LastUpdate: 1733200000},
			"1002": {Unread: 2},
		},
		Personal: []string{"1001"},
		Members:  []string{"1002"},
	})
	if err != nil {
		t.Fatal(err)
	}
	room := rooms["1001"].Room()
	if len(room.Messages) != 1 || room.Messages[0].ID != "901" || room.Messages[0].SendTime != 1733200300 ||
		room.Files[0].MessageID != "901" || room.Files[0].Size != 2048 || room.MessageNum != 5 {
		t.Errorf("unexpected room %+v", room)
	}

	// Merging keeps fields the update didn't send, and leaves out messages.
	cached := RoomData{"n": json.RawMessage(`"Team"`), "c": json.RawMessage(`4`)}
	cached.Merge(rooms["1001"])
	merged := cached.Room()
	if *merged.Name != "Team" || merged.MessageNum != 5 || len(merged.Messages) != 0 {
		t.Errorf("unexpected merge %+v", merged)
	}
}

func TestMessagesAndReactions(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.commands["send_chat"] = func(r *http.Request, pdata map[string]any) (any, string) {
		q := r.URL.Query()
		if q.Get("room_id") != "1001" || q.Get("read") != "1" || pdata["text"] != "hi" {
			t.Errorf("unexpected send_chat %s %v", r.URL.RawQuery, pdata)
		}
		if q.Get("edit_id") != "" {
			return []any{}, ""
		}
		return map[string]any{"new_message_id": "900"}, ""
	}
	fc.commands["delete_chat"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if q := r.URL.Query(); q.Get("chat_id") != "900" || q.Get("room_id") != "1001" {
			t.Errorf("unexpected delete_chat %s", r.URL.RawQuery)
		}
		return []any{}, ""
	}
	fc.commands["set_reaction"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if !reflect.DeepEqual(pdata["reaction_type"], []any{"yes"}) || r.URL.Query().Get("message_id") != "900" {
			t.Errorf("unexpected set_reaction %s %v", r.URL.RawQuery, pdata)
		}
		return []any{}, ""
	}
	fc.commands["unset_reaction"] = func(r *http.Request, pdata map[string]any) (any, string) {
		return map[string]any{"error": "REACTION_DENIED"}, ""
	}
	fc.commands["get_message"] = func(r *http.Request, pdata map[string]any) (any, string) {
		if r.URL.Query().Get("mlink") != "1001-900,1002-901" {
			t.Errorf("unexpected mlink %s", r.URL.RawQuery)
		}
		return json.RawMessage(`{"message_dat":{"1001":{"900":{"id":"900","aid":"4242","msg":"hi","type":"text_message_type","tm":"1733200000","utm":"1733200050","index":4,
		  "reactions":[{"reaction_type":"yes","accounts":[{"id":"4242"},{"id":5151}]}]}},
		  "1002":{"901":{"id":"901","aid":5151,"msg":"[deleted]","type":"delete_message_type","tm":1733200000,"utm":1733200060,"reactions":[]}}}}`), ""
	}
	fc.commands["read"] = func(r *http.Request, pdata map[string]any) (any, string) {
		q := r.URL.Query()
		if q.Get("mid") != "777" || q.Get("last_chat_id") != "900" || q.Get("unread") != "1" {
			t.Errorf("unexpected read %s", r.URL.RawQuery)
		}
		return map[string]any{"read_num": 3, "mention_num": 0}, ""
	}
	ctx := context.Background()
	if id, err := client.SendChat(ctx, 1001, "hi"); err != nil || id != "900" {
		t.Errorf("send: %q %v", id, err)
	}
	if err := client.EditChat(ctx, 1001, "900", "hi"); err != nil {
		t.Errorf("edit: %v", err)
	}
	if err := client.DeleteChat(ctx, 1001, "900"); err != nil {
		t.Errorf("delete: %v", err)
	}
	if err := client.SetReaction(ctx, 1001, "900", "yes"); err != nil {
		t.Errorf("set reaction: %v", err)
	}
	var gerr *GatewayError
	if err := client.UnsetReaction(ctx, 1001, "900"); !errors.As(err, &gerr) || gerr.Code != "REACTION_DENIED" {
		t.Errorf("expected a refusal, got %v", err)
	}
	messages, err := client.GetMessages(ctx, []MessageLink{{1001, "900"}, {1002, "901"}})
	if err != nil {
		t.Fatal(err)
	}
	msg := messages["1001"]["900"]
	if msg.UpdateTime != 1733200050 || len(msg.Reactions) != 1 || msg.Reactions[0].Accounts[1].ID != "5151" || msg.Deleted() {
		t.Errorf("unexpected message %+v", msg)
	}
	if !messages["1002"]["901"].Deleted() {
		t.Errorf("expected a deleted message")
	}
	if res, err := client.Read(ctx, 1001, "777", "900", true); err != nil || res.ReadNum != 3 {
		t.Errorf("read: %+v %v", res, err)
	}
	if _, err := client.Read(ctx, 1001, "", "900", false); err == nil {
		t.Error("read without a member ID went through")
	}
}

func TestUploadFile(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.commands["get_upload_file_info_sig_v4"] = func(r *http.Request, pdata map[string]any) (any, string) {
		list, _ := pdata["list"].([]any)
		item, _ := list[0].(map[string]any)
		if r.URL.Query().Get("room_id") != "1001" || item["name"] != "a.jpg" || item["size"] != float64(3) ||
			item["message"] != "caption" || pdata["noredirect"] != true || pdata["region"] != "tokyo" {
			t.Errorf("unexpected upload request %s %v", r.URL.RawQuery, pdata)
		}
		return map[string]any{"upload_info": []any{map[string]any{
			"acl": "private", "policy": "pol", "algorithm": "AWS4-HMAC-SHA256", "credential": "cred",
			"signature": "sig", "date": "20261203T000000Z", "disposition": "attachment", "uri": "up/a.jpg",
			"auth_token": "sts", "key": 0,
			"redirect": "https://www.chatwork.com/gateway.php?cmd=upload_file_finish&room_id=1001&chatwork_room_id=1001&file_id=55&extension=jpg&with_message=1&_t=old",
		}}}, ""
	}
	var s3Fields []string
	fc.s3 = func(r *http.Request) {
		mr, err := r.MultipartReader()
		if err != nil {
			t.Fatal(err)
		}
		for {
			part, err := mr.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(part)
			if part.FormName() == "file" {
				if part.FileName() != "a.jpg" || string(data) != "abc" {
					t.Errorf("unexpected file %q %q", part.FileName(), data)
				}
			} else if part.FormName() == "x-amz-security-token" && string(data) != "sts" {
				t.Errorf("unexpected token %q", data)
			}
			s3Fields = append(s3Fields, part.FormName())
		}
	}
	fc.commands["upload_file_finish"] = func(r *http.Request, pdata map[string]any) (any, string) {
		q := r.URL.Query()
		if q.Get("file_id") != "55" || q.Get("filename") != "a.jpg" || q.Get("extension") != "jpg" || q.Has("cmd") || q.Has("with_message") ||
			q.Get("myid") != "4242" || len(q["_t"]) != 0 || pdata["with_message"] != "1" {
			t.Errorf("unexpected finish %s %v", r.URL.RawQuery, pdata)
		}
		return map[string]any{"storage": map[string]any{"file": 3}}, ""
	}
	fileID, err := client.UploadFile(context.Background(), 1001, "a.jpg", []byte("abc"), "caption")
	if err != nil || fileID != 55 {
		t.Fatalf("upload: %d %v", fileID, err)
	}
	want := "key,acl,policy,x-amz-algorithm,x-amz-date,x-amz-credential,x-amz-signature,Content-Type,Content-Disposition,x-amz-server-side-encryption,x-amz-security-token,file"
	if got := strings.Join(s3Fields, ","); got != want {
		t.Errorf("unexpected storage form\n got %s\nwant %s", got, want)
	}
}

func TestDownloadFile(t *testing.T) {
	fc, client := bootstrapped(t)
	fc.files = map[string][]byte{"55": []byte("file data")}
	data, err := client.DownloadFile(context.Background(), 55, 100)
	if err != nil || string(data) != "file data" {
		t.Errorf("download: %q %v", data, err)
	}
	var tooLarge *TooLargeError
	if _, err = client.DownloadFile(context.Background(), 55, 4); !errors.As(err, &tooLarge) {
		t.Errorf("expected too large, got %v", err)
	}
	fc.loggedIn = false
	if _, err = client.DownloadFile(context.Background(), 55, 100); !errors.Is(err, ErrLoggedOut) {
		t.Errorf("expected logged out, got %v", err)
	}
}
