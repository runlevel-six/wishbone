// Package barcode reads retail barcode numbers and looks them up at UPCitemdb.
//
// Nothing here is used unless WISHBONE_BARCODE_ENABLED is set, because a lookup
// tells a third party which number was asked about.
package barcode

import (
	"errors"
	"strings"
)

// Source is what items.field_sources records for a field filled in from here.
const Source = "barcode"

// Format is the kind of barcode a number was printed as.
type Format string

const (
	UPCA  Format = "upca"
	UPCE  Format = "upce"
	EAN13 Format = "ean13"
	EAN8  Format = "ean8"
)

// ErrInvalid is a number that is not a complete retail barcode: something other
// than digits, the wrong length for its format, or a check digit that does not
// agree with the rest.
var ErrInvalid = errors.New("not a valid barcode number")

// maxTyped bounds what is worth reading at all: 13 digits and some spacing.
const maxTyped = 40

// Code is one validated reading of a barcode.
type Code struct {
	Format Format
	// Digits is the number to look up. A UPC-E is already expanded to the UPC-A
	// it abbreviates.
	Digits string
	// Printed is the number as it was given, which for a UPC-E is the short form
	// somebody can compare with the packet.
	Printed string
}

// GTIN is the number padded to fourteen digits, the form in which a UPC-A and
// the EAN-13 that begins with a zero are the same number.
func (c Code) GTIN() string { return pad14(c.Digits) }

// Parse validates raw as a barcode of the given format. An empty format means
// nobody knows: the number was typed. Spaces and hyphens are ignored, since
// that is how the digits are printed.
//
// It returns two codes for a typed eight-digit number that is valid both as an
// EAN-8 and as a UPC-E. Those are different products, so choosing is the
// caller's to put to a person.
func Parse(raw string, format Format) ([]Code, error) {
	if len(raw) > maxTyped {
		return nil, ErrInvalid
	}
	s := strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return nil, ErrInvalid
		}
	}
	// All zeros passes every check digit and is no product.
	if strings.Trim(s, "0") == "" {
		return nil, ErrInvalid
	}

	var try []Format
	switch format {
	case UPCA, UPCE, EAN13, EAN8:
		try = []Format{format}
	case "":
		switch len(s) {
		case 8:
			try = []Format{EAN8, UPCE}
		case 12:
			try = []Format{UPCA}
		case 13:
			try = []Format{EAN13}
		}
	}
	var codes []Code
	for _, f := range try {
		if c, ok := read(s, f); ok {
			codes = append(codes, c)
		}
	}
	if len(codes) == 0 {
		return nil, ErrInvalid
	}
	return codes, nil
}

// read interprets s as one format.
func read(s string, f Format) (Code, bool) {
	c := Code{Format: f, Digits: s, Printed: s}
	switch f {
	case EAN8:
		return c, len(s) == 8 && checkDigitOK(s)
	case EAN13:
		if len(s) != 13 || !checkDigitOK(s) {
			return Code{}, false
		}
		// The same number under its shorter name. The decoder reports every
		// UPC-A this way.
		if s[0] == '0' {
			c.Format, c.Digits = UPCA, s[1:]
		}
		return c, true
	case UPCE:
		if len(s) == 8 {
			expanded, ok := expandUPCE(s)
			c.Digits = expanded
			return c, ok && checkDigitOK(expanded)
		}
		// The decoder reports a UPC-E it read already expanded, with the EAN-13
		// leading zero.
		fallthrough
	case UPCA:
		if len(s) == 13 && s[0] == '0' {
			c.Digits = s[1:]
		}
		return c, len(c.Digits) == 12 && checkDigitOK(c.Digits)
	}
	return Code{}, false
}

// expandUPCE undoes the zero suppression of an eight-digit UPC-E: number system,
// six digits, check digit. The check digit is that of the UPC-A it stands for.
func expandUPCE(s string) (string, bool) {
	if len(s) != 8 || (s[0] != '0' && s[0] != '1') {
		return "", false
	}
	system, d, check := s[:1], s[1:7], s[7:]
	var body string
	switch d[5] {
	case '0', '1', '2':
		body = d[:2] + d[5:] + "0000" + d[2:5]
	case '3':
		body = d[:3] + "00000" + d[3:5]
	case '4':
		body = d[:4] + "00000" + d[4:5]
	default:
		body = d[:5] + "0000" + d[5:]
	}
	return system + body + check, true
}

// checkDigitOK verifies the GS1 modulo-10 check digit, which weights digits 3
// and 1 alternately from the right and so is the same rule at every length.
func checkDigitOK(s string) bool {
	sum := 0
	for i := 0; i < len(s); i++ {
		n := int(s[len(s)-1-i] - '0')
		if i%2 == 1 {
			n *= 3
		}
		sum += n
	}
	return sum%10 == 0
}

// normalize reads a number out of the provider's answer as a GTIN-14, or as ""
// when it is not one.
func normalize(s string) string {
	s = strings.TrimSpace(s)
	switch len(s) {
	case 8, 12, 13, 14:
	default:
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	return pad14(s)
}

func pad14(s string) string {
	if len(s) >= 14 {
		return s
	}
	return strings.Repeat("0", 14-len(s)) + s
}
