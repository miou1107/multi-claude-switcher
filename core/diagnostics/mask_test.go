package diagnostics

import "testing"

// TestMaskerCollapsesOneAccountToOnePseudonym pins the property the whole
// report is read through: the same account is the same name wherever it turns
// up, whether it appears as an address in the summary or as a bare UUID in a
// log line thirty lines further down.
func TestMaskerCollapsesOneAccountToOnePseudonym(t *testing.T) {
	m := NewMasker()
	m.RegisterAccount("0a1b2c3d-1111-4222-8333-444455556666", "sample@example.com")
	m.RegisterAccount("ae543f88-0f24-4ae6-ae21-3033915bca76", "other@example.com")

	got := m.Apply("sample@example.com switched; bucket 0a1b2c3d-1111-4222-8333-444455556666 has 91 files")
	want := "account-1 switched; bucket account-1 has 91 files"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if got := m.Apply("other@example.com"); got != "account-2" {
		t.Errorf("second account = %q, want account-2", got)
	}
}

// TestMaskerNumbersInFirstSeenOrder keeps two reports from the same machine
// comparable: registration order is the report's own order, not map order.
func TestMaskerNumbersInFirstSeenOrder(t *testing.T) {
	m := NewMasker()
	m.RegisterOrg("1b2c3d4e-2222-4333-8444-555566667777")
	m.RegisterOrg("245fb00c-4b74-4d8d-9ba8-3580e216ff85")
	if got := m.Apply("1b2c3d4e-2222-4333-8444-555566667777"); got != "org-A" {
		t.Errorf("first org = %q, want org-A", got)
	}
	if got := m.Apply("245fb00c-4b74-4d8d-9ba8-3580e216ff85"); got != "org-B" {
		t.Errorf("second org = %q, want org-B", got)
	}
}

// TestMaskerKeepsOnePseudonymPerValue guards the ordering trap: a UUID that
// arrives in two roles must not get two names depending on which call came
// first, or the report says two different things about one thing.
func TestMaskerKeepsOnePseudonymPerValue(t *testing.T) {
	shared := "1b2c3d4e-2222-4333-8444-555566667777"

	m1 := NewMasker()
	m1.RegisterAccount(shared, "")
	m1.RegisterOrg(shared)

	m2 := NewMasker()
	m2.RegisterOrg(shared)
	m2.RegisterAccount(shared, "")

	if got := m1.Apply(shared); got != "account-1" {
		t.Errorf("account-first = %q, want account-1", got)
	}
	if got := m2.Apply(shared); got != "org-A" {
		t.Errorf("org-first = %q, want org-A", got)
	}
	if m1.Apply(shared+" "+shared) != "account-1 account-1" {
		t.Error("a value must mask to one name within one report")
	}
}

// TestMaskerIgnoresEmptyRegistrations stops an unsigned-in profile, whose email
// and uuid are both "", from turning every empty string in the report into
// account-1.
func TestMaskerIgnoresEmptyRegistrations(t *testing.T) {
	m := NewMasker()
	m.RegisterAccount("", "")
	m.RegisterOrg("")
	if got := m.Apply("nothing to mask here"); got != "nothing to mask here" {
		t.Errorf("got %q, want the input unchanged", got)
	}
}
