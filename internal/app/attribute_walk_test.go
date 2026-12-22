package app

import "testing"

// A list of 128 attributes or more is sent with the extended data type, whose
// length octet counts from 256.
func TestExtendedAttributeListIsWalked(t *testing.T) {
	value := append([]byte{extAttributeList, 4}, make([]byte, 260)...)
	b := BuildResponse(nil, Control{Fir: true, Fin: true}, FuncResponse, 0, ObjectHeader{
		Group: 0, Variation: 255, Range: Range{Count: 1}, Data: value,
	})
	f, err := ParseFragment(nil, b)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Objects) != 1 || len(f.Objects[0].Data) != len(value) {
		t.Errorf("objects = %+v", f.Objects)
	}
}
