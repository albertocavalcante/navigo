package navigo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/cdp"
	cdpinput "github.com/albertocavalcante/navigo/cdp/proto/input"
)

func TestKeyEventSpec(t *testing.T) {
	t.Parallel()

	tests := []struct {
		key      string
		wantKey  string
		wantCode string
		wantText string
		wantVK   int
	}{
		{key: "Enter", wantKey: "Enter", wantCode: "Enter", wantText: "\r", wantVK: 13},
		{key: "Escape", wantKey: "Escape", wantCode: "Escape", wantText: "", wantVK: 27},
		{key: "ArrowLeft", wantKey: "ArrowLeft", wantCode: "ArrowLeft", wantText: "", wantVK: 37},
	}

	for _, test := range tests {
		spec, err := keyEventSpec(test.key)
		if err != nil {
			t.Fatalf("keyEventSpec(%q) error = %v", test.key, err)
		}
		if spec.key != test.wantKey || spec.code != test.wantCode || spec.text != test.wantText || spec.windowsVirtualKeyCode != test.wantVK {
			t.Fatalf("keyEventSpec(%q) = %+v", test.key, spec)
		}
	}
}

// usLayoutKeys is the expected DOM code and keyCode for printable characters
// on the US layout, listed independently of the implementation. It ends with
// characters that layout cannot produce, which must not be guessed.
func usLayoutKeys() []keySpec {
	var keys []keySpec
	add := func(chars, code string, vk int) {
		for _, r := range chars {
			c := string(r)
			keys = append(keys, keySpec{key: c, code: code, text: c, windowsVirtualKeyCode: vk})
		}
	}
	for i, r := range "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		add(string(r)+string(r-'A'+'a'), "Key"+string(r), 65+i)
	}
	for i, chars := range []string{"0)", "1!", "2@", "3#", "4$", "5%", "6^", "7&", "8*", "9("} {
		add(chars, "Digit"+string(rune('0'+i)), 48+i)
	}
	add(" ", "Space", 32)
	add(";:", "Semicolon", 186)
	add("=+", "Equal", 187)
	add(",<", "Comma", 188)
	add("-_", "Minus", 189)
	add(".>", "Period", 190)
	add("/?", "Slash", 191)
	add("`~", "Backquote", 192)
	add("[{", "BracketLeft", 219)
	add("\\|", "Backslash", 220)
	add("]}", "BracketRight", 221)
	add("'\"", "Quote", 222)
	add("é€ß", "", 0)

	return keys
}

func TestKeyEventSpecUSLayout(t *testing.T) {
	t.Parallel()

	for _, want := range usLayoutKeys() {
		got, err := keyEventSpec(want.key)
		if err != nil {
			t.Fatalf("keyEventSpec(%q) error = %v", want.key, err)
		}
		if got != want {
			t.Errorf("keyEventSpec(%q) = %+v, want %+v", want.key, got, want)
		}
	}
}

// Control characters act as the named key that produces them.
func TestKeyEventSpecControlCharacters(t *testing.T) {
	t.Parallel()

	for char, name := range controlKeys {
		got, err := keyEventSpec(char)
		if err != nil {
			t.Fatalf("keyEventSpec(%q) error = %v", char, err)
		}
		want, err := keyEventSpec(name)
		if err != nil {
			t.Fatalf("keyEventSpec(%q) error = %v", name, err)
		}
		if got != want || got.windowsVirtualKeyCode == 0 {
			t.Errorf("keyEventSpec(%q) = %+v, want %+v", char, got, want)
		}
	}
}

var controlKeys = map[string]string{
	"\r": "Enter", "\n": "Enter", "\t": "Tab", "\b": "Backspace", "\x1b": "Escape", "\x7f": "Delete",
}

// A Windows virtual key code is not a native one elsewhere. Sent as such,
// Escape opened chrome://settings/help in headless Chrome on macOS.
func TestPressSendsNoNativeKeyCode(t *testing.T) {
	t.Parallel()

	transport := newFakeTransport()
	conn := cdp.NewConn(transport)
	page := &Page{session: conn.RootSession()}
	done := make(chan error, 1)
	go func() { done <- conn.Run(context.Background()) }()
	defer func() {
		_ = conn.Close()
		if err := <-done; err != nil && !errors.Is(err, io.EOF) {
			t.Errorf("conn.Run() error = %v", err)
		}
	}()

	pressErr := make(chan error, 1)
	go func() { pressErr <- page.Keyboard().Press(context.Background(), "Escape") }()

	for id := 1; id <= 2; id++ {
		select {
		case sent := <-transport.sends:
			var msg struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(sent, &msg); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if msg.Method != cdpinput.CommandDispatchKeyEvent {
				t.Fatalf("method = %q", msg.Method)
			}
			if code, ok := msg.Params["nativeVirtualKeyCode"]; ok {
				t.Errorf("%v nativeVirtualKeyCode = %v, want omitted", msg.Params["type"], code)
			}
			transport.reads <- []byte(`{"id":` + strconv.Itoa(id) + `,"result":{}}`)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for a key event")
		}
	}
	if err := <-pressErr; err != nil {
		t.Fatalf("Press() error = %v", err)
	}
}
