package main

import "bytes"

var (
	startPaste = []byte("\x1b[200~")
	endPaste   = []byte("\x1b[201~")
)

const maxPaste = 16 * 1024

type pasteParser struct {
	pending []byte
	inPaste bool
	literal bool
}

type pasteReplacement func(payload []byte) (replacement []byte, discardTrailing bool)

func (p *pasteParser) feed(input []byte, send func([]byte) error, replace pasteReplacement) error {
	p.pending = append(p.pending, input...)
	for len(p.pending) != 0 {
		marker := startPaste
		if p.inPaste {
			marker = endPaste
		}
		if i := bytes.Index(p.pending, marker); i >= 0 {
			end := i + len(marker)
			var err error
			switch {
			case !p.inPaste:
				err = send(p.pending[:i])
			case p.literal:
				err = send(p.pending[:end])
			default:
				var discard bool
				discard, err = p.writePaste(i, send, replace)
				if discard {
					end = len(p.pending)
				}
			}
			if err != nil {
				return err
			}
			p.pending = p.pending[end:]
			p.inPaste, p.literal = !p.inPaste, false
			continue
		}
		keep := markerSuffix(p.pending, marker)
		ready := len(p.pending) - keep
		if p.inPaste && !p.literal {
			if ready <= maxPaste {
				break
			}
			if err := send(startPaste); err != nil {
				return err
			}
		}
		if err := send(p.pending[:ready]); err != nil {
			return err
		}
		p.pending = p.pending[ready:]
		p.literal = p.inPaste
		break
	}
	return nil
}

func (p *pasteParser) writePaste(n int, send func([]byte) error, replace pasteReplacement) (bool, error) {
	data := p.pending[:n]
	discard := false
	if replace != nil && n <= maxPaste {
		data, discard = replace(data)
		if data == nil {
			return discard, nil // Upload delivery is out of band; write nothing to the SSH PTY.
		}
	}
	frame := append(append(bytes.Clone(startPaste), data...), endPaste...)
	return discard, send(frame)
}

func markerSuffix(data, marker []byte) int {
	for n := min(len(data), len(marker)-1); n > 0; n-- {
		if bytes.HasSuffix(data, marker[:n]) {
			return n
		}
	}
	return 0
}

func (p *pasteParser) flush(send func([]byte) error) error {
	data := p.pending
	if p.inPaste && !p.literal {
		data = append(bytes.Clone(startPaste), data...)
	}
	*p = pasteParser{}
	return send(data)
}

// Confirmation only accepts literal keys, not characters inside terminal sequences.
type confirmationKeys struct {
	state        byte
	insideEscape bool
	utf8Left     uint8
	utf8Low      byte
	utf8High     byte
}

func (k *confirmationKeys) plain(b byte) bool {
	if k.utf8Continuation(b) {
		return false
	}
	const esc = 0x1b
	switch k.state {
	case ']', 'P', 'X', '^', '_': // OSC and other terminal strings.
		if b == 0x9c || (b == '\\' && k.insideEscape) || (b == 7 && k.state == ']') {
			k.state = 0
		}
		k.insideEscape = b == esc
		return false
	}
	if b == esc {
		k.state = esc
		return false
	}
	if b >= 0x80 && b <= 0x9f {
		k.state, b = esc, b-0x40
	}
	switch k.state {
	case 0:
		return b < 0x80
	case esc:
		switch {
		case bytes.IndexByte([]byte("[O]PX^_"), b) >= 0:
			k.state, k.insideEscape = b, false
		case b >= 0x20 && b <= 0x2f:
			k.state = ' '
		default:
			k.state = 0 // For example, the y of Alt+y.
		}
	case '[', 'O':
		if b >= 0x40 && b <= 0x7e {
			k.state = 0
		}
	case ' ':
		if b >= 0x30 && b <= 0x7e {
			k.state = 0
		}
	}
	return false
}

// A UTF-8 continuation can have the same byte value as a standalone C1 control.
func (k *confirmationKeys) utf8Continuation(b byte) bool {
	if k.utf8Left != 0 && b >= k.utf8Low && b <= k.utf8High {
		k.utf8Left--
		k.utf8Low, k.utf8High = 0x80, 0xbf
		return true
	}
	k.utf8Left, k.utf8Low, k.utf8High = 0, 0x80, 0xbf
	switch {
	case b >= 0xc2 && b <= 0xdf:
		k.utf8Left = 1
	case b >= 0xe0 && b <= 0xef:
		k.utf8Left = 2
		if b == 0xe0 {
			k.utf8Low = 0xa0
		} else if b == 0xed {
			k.utf8High = 0x9f
		}
	case b >= 0xf0 && b <= 0xf4:
		k.utf8Left = 3
		if b == 0xf0 {
			k.utf8Low = 0x90
		} else if b == 0xf4 {
			k.utf8High = 0x8f
		}
	}
	return false
}
