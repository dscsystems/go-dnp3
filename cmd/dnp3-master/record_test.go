package main

import (
	"testing"

	"github.com/dscsystems/go-dnp3"
	"github.com/dscsystems/go-dnp3/master"
)

func TestOctetStringsAreRecorded(t *testing.T) {
	for want, u := range map[string]master.Update{
		"hello":  {Type: dnp3.TypeOctetString, OctetString: dnp3.OctetString("hello")},
		"0x00ff": {Type: dnp3.TypeOctetString, OctetString: dnp3.OctetString{0, 0xFF}},
		"login:": {Type: dnp3.TypeVirtualTerminal, OctetString: dnp3.OctetString("login:")},
	} {
		if got, _, _ := describeUpdate(u); got != want {
			t.Errorf("recorded %q, want %q", got, want)
		}
	}
}
