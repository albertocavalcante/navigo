package navigo

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/albertocavalcante/navigo/launcher"
)

// TestPressWithLocalChrome checks what a page's keydown handler sees for every
// key in usLayoutKeys, and that the character is still typed.
func TestPressWithLocalChrome(t *testing.T) {
	if testing.Short() || os.Getenv("NAVIGO_TEST_CHROME") != "1" {
		t.Skip("set NAVIGO_TEST_CHROME=1 to run with local Chrome")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	proc, err := (launcher.Local{}).Launch(ctx, launcher.Options{Headless: true})
	if err != nil {
		t.Fatalf("launch local Chrome: %v", err)
	}
	defer func() { _ = proc.Close() }()
	browser, err := Connect(ctx, proc.RemoteURL())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = browser.Close() }()
	page, err := browser.NewPage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = page.Evaluate(ctx, `(() => {
		const input = document.body.appendChild(document.createElement("input"));
		input.focus();
		window.seen = [];
		input.addEventListener("keydown", e => window.seen.push([e.key, e.code, e.keyCode, e.shiftKey]));
	})()`); err != nil {
		t.Fatal(err)
	}

	for _, want := range usLayoutKeys() {
		if _, err = page.Evaluate(ctx, `(() => { window.seen = []; document.querySelector("input").value = ""; })()`); err != nil {
			t.Fatal(err)
		}
		if err = page.Keyboard().Press(ctx, want.key); err != nil {
			t.Fatalf("Press(%q) error = %v", want.key, err)
		}
		got, evalErr := page.Evaluate(ctx, `JSON.stringify([window.seen, document.querySelector("input").value])`)
		if evalErr != nil {
			t.Fatal(evalErr)
		}
		expected, marshalErr := json.Marshal([]any{
			[]any{[]any{want.key, want.code, want.windowsVirtualKeyCode, false}},
			want.key,
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		var actual []any
		text, _ := got.(string)
		if err = json.Unmarshal([]byte(text), &actual); err != nil {
			t.Fatalf("decode %v: %v", got, err)
		}
		normalized, marshalErr := json.Marshal(actual)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if string(normalized) != string(expected) {
			t.Errorf("Press(%q): got %s, want %s", want.key, normalized, expected)
		}
	}

	// Control characters reach the page as their named keys and edit the value.
	// \x1b is left to the unit test: Escape navigates headless Chrome on macOS
	// away, see https://github.com/albertocavalcante/navigo/issues/50.
	for _, test := range []struct {
		char, key string
		keyCode   int
		value     string
	}{
		{"\b", "Backspace", 8, "a"},
		{"\x7f", "Delete", 46, "ab"},
		{"\r", "Enter", 13, "ab"},
		{"\n", "Enter", 13, "ab"},
		{"\t", "Tab", 9, "ab"},
	} {
		if _, err = page.Evaluate(ctx, `(() => {
			window.seen = [];
			const input = document.querySelector("input");
			input.value = "ab";
			input.focus();
			input.setSelectionRange(2, 2);
		})()`); err != nil {
			t.Fatal(err)
		}
		if err = page.Keyboard().Press(ctx, test.char); err != nil {
			t.Fatalf("Press(%q) error = %v", test.char, err)
		}
		got, err := page.Evaluate(ctx, `JSON.stringify([window.seen, document.querySelector("input").value])`)
		if err != nil {
			t.Fatalf("after Press(%q): %v", test.char, err)
		}
		expected, err := json.Marshal([]any{
			[]any{[]any{test.key, test.key, test.keyCode, false}},
			test.value,
		})
		if err != nil {
			t.Fatal(err)
		}
		var actual []any
		text, _ := got.(string)
		if err = json.Unmarshal([]byte(text), &actual); err != nil {
			t.Fatalf("decode %v: %v", got, err)
		}
		normalized, err := json.Marshal(actual)
		if err != nil {
			t.Fatal(err)
		}
		if string(normalized) != string(expected) {
			t.Errorf("Press(%q): got %s, want %s", test.char, normalized, expected)
		}
	}
}
