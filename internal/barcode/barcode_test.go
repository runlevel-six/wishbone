package barcode

import (
	"errors"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		format    Format
		want      []Code // nil means invalid
	}{
		{"UPC-A", "036000291452", "", []Code{{UPCA, "036000291452", "036000291452"}}},
		{"UPC-A as printed", " 0 36000-29145 2 ", UPCA, []Code{{UPCA, "036000291452", "036000291452"}}},
		{"UPC-A, wrong check digit", "036000291453", "", nil},
		{"EAN-13", "4006381333931", "", []Code{{EAN13, "4006381333931", "4006381333931"}}},
		{"EAN-13, wrong check digit", "4006381333932", EAN13, nil},
		{"UPC-A as the decoder reports it", "0036000291452", EAN13, []Code{{UPCA, "036000291452", "0036000291452"}}},
		{"EAN-8", "96385074", "", []Code{{EAN8, "96385074", "96385074"}}},
		{"EAN-8, wrong check digit", "96385075", "", nil},
		{"UPC-E typed", "04252614", "", []Code{{UPCE, "042100005264", "04252614"}}},
		{"UPC-E scanned, already expanded", "0042100005264", UPCE, []Code{{UPCE, "042100005264", "0042100005264"}}},
		{"UPC-E, wrong check digit", "04252615", UPCE, nil},
		{"UPC-E has only number systems 0 and 1", "24252614", UPCE, nil},
		// 0123456 checks as an EAN-8 with 5 and as the UPC-A 012345000065 with 5.
		{"eight digits, both readings valid", "01234565", "", []Code{
			{EAN8, "01234565", "01234565"}, {UPCE, "012345000065", "01234565"},
		}},
		{"the same, scanned as EAN-8", "01234565", EAN8, []Code{{EAN8, "01234565", "01234565"}}},
		{"the same, scanned as UPC-E", "01234565", UPCE, []Code{{UPCE, "012345000065", "01234565"}}},
		{"format and length disagree", "4006381333931", UPCA, nil},
		{"an EAN-13 is not a UPC-E", "4006381333931", UPCE, nil},
		{"unknown format", "036000291452", "qr", nil},
		{"empty", "", "", nil},
		{"wrong length", "12345", "", nil},
		{"letters", "03600029145A", "", nil},
		{"digits of another script", "٠٣٦٠٠٠٢٩١٤٥٢", "", nil},
		{"all zeros", "000000000000", "", nil},
		{"far too long", "0360002914520360002914520360002914520360002914", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.raw, tc.format)
			if tc.want == nil {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("Parse = %v, %v; want ErrInvalid", got, err)
				}
				return
			}
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("Parse = %v, %v; want %v", got, err, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("reading %d = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// One case per expansion rule, chosen by the sixth digit.
func TestExpandUPCE(t *testing.T) {
	for short, want := range map[string]string{
		"01234505": "012000003455",
		"04252614": "042100005264",
		"01234523": "012200003453",
		"01234531": "012300000451",
		"01234543": "012340000053",
		"01234565": "012345000065",
		"01234593": "012345000093",
	} {
		if got, ok := expandUPCE(short); !ok || got != want {
			t.Errorf("expandUPCE(%s) = %s, %v; want %s", short, got, ok, want)
		}
	}
}

func TestClipKeepsCharactersWhole(t *testing.T) {
	if got := Clip("  caféé ", 6); got != "café" {
		t.Errorf("Clip = %q", got)
	}
}
