package connector

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"

	"github.com/rafalenden/mautrix-olx/pkg/olx"
)

// Only a message of yours that's been read has a read time to keep. Anything
// else keeps nothing, so an edit of it leaves what was kept alone.
func TestOnlyYourReadMessagesKeepAReadTime(t *testing.T) {
	read := olx.Message{Type: olx.MessageSent, ReadAt: "2026-01-01T12:00:00.5Z"}
	want := time.Date(2026, 1, 1, 12, 0, 0, 500_000_000, time.UTC).UnixMilli()
	if meta := readMetadata(read); meta == nil || meta.ReadAt != want {
		t.Errorf("read message keeps %+v, want %d", meta, want)
	}
	for name, message := range map[string]olx.Message{
		"unread":  {Type: olx.MessageSent},
		"theirs":  {Type: olx.MessageReceived, ReadAt: "2026-01-01T12:00:00Z"},
		"system":  {Type: olx.MessageSent, IsSystem: true, ReadAt: "2026-01-01T12:00:00Z"},
		"garbled": {Type: olx.MessageSent, ReadAt: "soon"},
	} {
		if meta := readMetadata(message); meta != nil {
			t.Errorf("%s message keeps %+v, want nothing", name, meta)
		}
	}
	client := &Client{texts: textsFor("www.olx.pl"), location: time.UTC}
	read.Text = "Dzień dobry"
	for _, part := range client.convertMessage(context.Background(), nil, nil, read).Parts {
		if meta, ok := part.DBMetadata.(*MessageMetadata); !ok || meta.ReadAt != want {
			t.Errorf("bridged part keeps %+v, want %d", part.DBMetadata, want)
		}
	}
}

// A message bridged before it was read gets its time in the bridge's database
// once it is, where it can be read as `read_at` in the message's metadata.
func TestReadTimesAreKeptWithTheMessages(t *testing.T) {
	ctx := context.Background()
	raw, err := dbutil.NewFromConfig("mautrix-olx", dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + filepath.Join(t.TempDir(), "bridge.db") + "?_txlock=immediate",
		MaxOpenConns: 1, MaxIdleConns: 1,
	}}, dbutil.ZeroLogger(zerolog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	db := database.New("", (&OLXConnector{}).GetDBMetaTypes(), raw)
	if err := db.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	room := networkid.PortalKey{ID: "c1", Receiver: "me"}
	if err := db.Portal.Insert(ctx, &database.Portal{PortalKey: room}); err != nil {
		t.Fatal(err)
	}
	if err := db.Ghost.Insert(ctx, &database.Ghost{ID: "ghost"}); err != nil {
		t.Fatal(err)
	}
	for _, message := range []networkid.MessageID{"m1", "m2"} {
		for _, part := range []networkid.PartID{"text", "file0"} {
			err := db.Message.Insert(ctx, &database.Message{
				ID: message, PartID: part, MXID: id.EventID("$" + string(message) + string(part)), Room: room, SenderID: "ghost", Timestamp: time.Now(),
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	client := &Client{
		main:  &OLXConnector{Bridge: &bridgev2.Bridge{DB: db}},
		login: &bridgev2.UserLogin{UserLogin: &database.UserLogin{ID: "me"}},
	}
	times := map[string]string{"m1": "2026-01-01T12:00:00.5Z", "never-bridged": "2026-01-01T13:00:00Z", "garbled": "soon"}
	// Twice, as every later read in the thread keeps them again.
	for range 2 {
		if err := client.keepReadTimes(ctx, times); err != nil {
			t.Fatal(err)
		}
	}
	kept := func(mxid string) (readAt *int64) {
		err := raw.QueryRow(ctx, "SELECT json_extract(metadata, '$.read_at') FROM message WHERE mxid = ?", mxid).Scan(&readAt)
		if err != nil {
			t.Fatal(err)
		}
		return readAt
	}
	want := time.Date(2026, 1, 1, 12, 0, 0, 500_000_000, time.UTC).UnixMilli()
	for _, mxid := range []string{"$m1text", "$m1file0"} {
		if got := kept(mxid); got == nil || *got != want {
			t.Errorf("%s read at %v, want %d", mxid, got, want)
		}
	}
	if got := kept("$m2text"); got != nil {
		t.Errorf("an unread message read at %d", *got)
	}
}
