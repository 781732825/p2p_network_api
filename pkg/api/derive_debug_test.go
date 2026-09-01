package api

import (
	"encoding/hex"
	"testing"
)

func TestDeriveDebug(t *testing.T) {
	st := deriveDeviceIdentity("MAC=AA-BB-CC-DD-EE-FF|SN=XYZ789", 6)
	t.Logf("Key=%q(len %d) Salt=%q(len %d)", st.Key, len(st.Key), st.Salt, len(st.Salt))
	pub, err := hex.DecodeString(st.Pub)
	if err != nil {
		t.Fatalf("pub hex: %v", err)
	}
	salt, err := hex.DecodeString(st.Salt)
	if err != nil {
		t.Fatalf("salt hex: %v", err)
	}
	priv, err := hex.DecodeString(st.Priv)
	if err != nil {
		t.Fatalf("priv hex: %v", err)
	}
	t.Logf("pub=%d salt=%d priv=%d", len(pub), len(salt), len(priv))
	if len(pub) != 32 || len(salt) != 16 || len(priv) != 64 {
		t.Fatal("bad lengths")
	}
	st2 := deriveDeviceIdentity("MAC=AA-BB-CC-DD-EE-FF|SN=XYZ789", 6)
	if st2.Key != st.Key || st2.Pub != st.Pub || st2.Priv != st.Priv {
		t.Fatal("derivation not deterministic")
	}
}
