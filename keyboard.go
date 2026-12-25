package navigo

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/albertocavalcante/navigo/cdp"
	cdpinput "github.com/albertocavalcante/navigo/cdp/proto/input"
)

type Keyboard struct {
	session *cdp.Session
}

func (p *Page) Keyboard() *Keyboard {
	if p.keyboard.session == nil {
		p.keyboard.session = p.session
	}
	return &p.keyboard
}

func (k *Keyboard) Type(ctx context.Context, text string) error {
	if err := cdpinput.InsertText(text).Do(ctx, k.session); err != nil {
		return fmt.Errorf("keyboard type: %w", err)
	}

	return nil
}

// Press sends a keydown and keyup for one named key or single character. It
// holds no modifiers: "A" and "!" type those characters with event.shiftKey
// false, and their event.code and event.keyCode follow the US layout. The
// control characters \r, \n, \t, \b, \x1b and \x7f press Enter, Enter, Tab,
// Backspace, Escape and Delete.
func (k *Keyboard) Press(ctx context.Context, key string) error {
	keySpec, err := keyEventSpec(key)
	if err != nil {
		return err
	}

	keyDown := cdpinput.DispatchKeyEvent(cdpinput.DispatchKeyEventParamsTypeKeyDown).
		WithKey(keySpec.key).
		WithCode(keySpec.code).
		WithWindowsVirtualKeyCode(keySpec.windowsVirtualKeyCode).
		WithNativeVirtualKeyCode(keySpec.windowsVirtualKeyCode)
	if keySpec.text != "" {
		keyDown = keyDown.WithText(keySpec.text).WithUnmodifiedText(keySpec.text)
	}
	if err := keyDown.Do(ctx, k.session); err != nil {
		return fmt.Errorf("keyboard press: %w", err)
	}

	keyUp := cdpinput.DispatchKeyEvent(cdpinput.DispatchKeyEventParamsTypeKeyUp).
		WithKey(keySpec.key).
		WithCode(keySpec.code).
		WithWindowsVirtualKeyCode(keySpec.windowsVirtualKeyCode).
		WithNativeVirtualKeyCode(keySpec.windowsVirtualKeyCode)
	if err := keyUp.Do(ctx, k.session); err != nil {
		return fmt.Errorf("keyboard press: %w", err)
	}

	return nil
}

type keySpec struct {
	key                   string
	code                  string
	text                  string
	windowsVirtualKeyCode int
}

func keyEventSpec(key string) (keySpec, error) {
	switch key {
	case "Enter", "\r", "\n":
		return keySpec{
			key:                   "Enter",
			code:                  "Enter",
			text:                  "\r",
			windowsVirtualKeyCode: 13,
		}, nil
	case "Tab", "\t":
		return keySpec{
			key:                   "Tab",
			code:                  "Tab",
			text:                  "\t",
			windowsVirtualKeyCode: 9,
		}, nil
	case "Backspace", "\b":
		return keySpec{
			key:                   "Backspace",
			code:                  "Backspace",
			windowsVirtualKeyCode: 8,
		}, nil
	case "Escape", "\x1b":
		return keySpec{
			key:                   "Escape",
			code:                  "Escape",
			windowsVirtualKeyCode: 27,
		}, nil
	case "ArrowLeft":
		return keySpec{
			key:                   "ArrowLeft",
			code:                  "ArrowLeft",
			windowsVirtualKeyCode: 37,
		}, nil
	case "ArrowUp":
		return keySpec{
			key:                   "ArrowUp",
			code:                  "ArrowUp",
			windowsVirtualKeyCode: 38,
		}, nil
	case "ArrowRight":
		return keySpec{
			key:                   "ArrowRight",
			code:                  "ArrowRight",
			windowsVirtualKeyCode: 39,
		}, nil
	case "ArrowDown":
		return keySpec{
			key:                   "ArrowDown",
			code:                  "ArrowDown",
			windowsVirtualKeyCode: 40,
		}, nil
	case "Delete", "\x7f":
		return keySpec{
			key:                   "Delete",
			code:                  "Delete",
			windowsVirtualKeyCode: 46,
		}, nil
	}

	r, size := utf8.DecodeRuneInString(key)
	if r == utf8.RuneError || size != len(key) {
		return keySpec{}, fmt.Errorf("keyboard press: unsupported key %q", key)
	}

	code, virtualKeyCode := usLayoutKey(r)

	return keySpec{
		key:                   key,
		code:                  code,
		text:                  key,
		windowsVirtualKeyCode: virtualKeyCode,
	}, nil
}

// usLayoutKey returns the DOM code and Windows virtual key code of the key that
// types r on a US keyboard. A shifted character reports the key it shares, so
// "!" is Digit1. Characters that layout cannot type return "" and 0 rather
// than a guess, which could name an unrelated key such as Delete.
func usLayoutKey(r rune) (string, int) {
	switch {
	case r >= 'a' && r <= 'z':
		r -= 'a' - 'A'
		fallthrough
	case r >= 'A' && r <= 'Z':
		return "Key" + string(r), int(r)
	}

	switch r {
	case '0', ')':
		return "Digit0", 48
	case '1', '!':
		return "Digit1", 49
	case '2', '@':
		return "Digit2", 50
	case '3', '#':
		return "Digit3", 51
	case '4', '$':
		return "Digit4", 52
	case '5', '%':
		return "Digit5", 53
	case '6', '^':
		return "Digit6", 54
	case '7', '&':
		return "Digit7", 55
	case '8', '*':
		return "Digit8", 56
	case '9', '(':
		return "Digit9", 57
	case ' ':
		return "Space", 32
	case ';', ':':
		return "Semicolon", 186
	case '=', '+':
		return "Equal", 187
	case ',', '<':
		return "Comma", 188
	case '-', '_':
		return "Minus", 189
	case '.', '>':
		return "Period", 190
	case '/', '?':
		return "Slash", 191
	case '`', '~':
		return "Backquote", 192
	case '[', '{':
		return "BracketLeft", 219
	case '\\', '|':
		return "Backslash", 220
	case ']', '}':
		return "BracketRight", 221
	case '\'', '"':
		return "Quote", 222
	}

	return "", 0
}
