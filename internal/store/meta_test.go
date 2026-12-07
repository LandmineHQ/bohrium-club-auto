package store

import (
	"testing"
)

func TestMetaRoundTrip(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if _, ok, err := st.GetMeta("desktop_update_status"); err != nil || ok {
		t.Fatalf("GetMeta on a missing key = ok %v, err %v; want false, nil", ok, err)
	}

	if err := st.SetMeta("desktop_update_status", `{"latestVersion":"0.12.0"}`); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	value, ok, err := st.GetMeta("desktop_update_status")
	if err != nil || !ok {
		t.Fatalf("GetMeta after set = ok %v, err %v; want true, nil", ok, err)
	}
	if value != `{"latestVersion":"0.12.0"}` {
		t.Fatalf("GetMeta value = %q", value)
	}

	// A second write must replace rather than duplicate the row.
	if err := st.SetMeta("desktop_update_status", `{"latestVersion":"0.13.0"}`); err != nil {
		t.Fatalf("SetMeta overwrite: %v", err)
	}
	if value, _, _ := st.GetMeta("desktop_update_status"); value != `{"latestVersion":"0.13.0"}` {
		t.Fatalf("GetMeta after overwrite = %q", value)
	}

	if err := st.DeleteMeta("desktop_update_status"); err != nil {
		t.Fatalf("DeleteMeta: %v", err)
	}
	if _, ok, err := st.GetMeta("desktop_update_status"); err != nil || ok {
		t.Fatalf("GetMeta after delete = ok %v, err %v; want false, nil", ok, err)
	}
	// Deleting an absent key is not an error.
	if err := st.DeleteMeta("desktop_update_status"); err != nil {
		t.Fatalf("DeleteMeta on a missing key: %v", err)
	}
}

func TestMetaRejectsEmptyKey(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	if _, _, err := st.GetMeta("  "); err == nil {
		t.Fatal("GetMeta with an empty key must fail")
	}
	if err := st.SetMeta("", "x"); err == nil {
		t.Fatal("SetMeta with an empty key must fail")
	}
	if err := st.DeleteMeta(""); err == nil {
		t.Fatal("DeleteMeta with an empty key must fail")
	}
}
