package domain

import (
	"errors"
	"testing"
	"time"
)

func TestPackagesHaveFixedCreditAndIDRValues(t *testing.T) {
	want := map[PackageSize]Package{10: {Size: 10, Credits: 10_000_000, Amount: 180_000}, 50: {Size: 50, Credits: 50_000_000, Amount: 900_000}, 100: {Size: 100, Credits: 100_000_000, Amount: 1_800_000}}
	for size, expected := range want {
		got, err := PackageFor(size)
		if err != nil || got != expected {
			t.Fatalf("package %d = %#v, %v; want %#v", size, got, err, expected)
		}
		if got.USDCents() != int64(size)*100 {
			t.Fatalf("package %d USDCents = %d, want %d", size, got.USDCents(), int64(size)*100)
		}
		if got.IsCustom() {
			t.Fatalf("preset package %d marked custom", size)
		}
	}
	if _, err := PackageFor(25); !errors.Is(err, ErrInvalidPackage) {
		t.Fatalf("unsupported package error = %v", err)
	}
}

func TestCustomPackagesConvertIDRToCreditsAndUSDCents(t *testing.T) {
	for _, tc := range []struct {
		amount  IDR
		credits CreditMicros
		cents   int64
	}{
		{18_000, 1_000_000, 100},
		{20_000, 1_111_111, 111},
		{18_000_000, 1_000_000_000, 100_000},
	} {
		got, err := CustomPackage(tc.amount)
		if err != nil {
			t.Fatalf("CustomPackage(%d): %v", tc.amount, err)
		}
		if got.Size != 0 || !got.IsCustom() || got.Credits != tc.credits || got.Amount != tc.amount {
			t.Fatalf("CustomPackage(%d) = %#v, want credits %d", tc.amount, got, tc.credits)
		}
		if cents := got.USDCents(); cents != tc.cents {
			t.Fatalf("CustomPackage(%d) USDCents = %d, want %d", tc.amount, cents, tc.cents)
		}
	}
	for _, amount := range []IDR{17_999, 18_000_001} {
		if _, err := CustomPackage(amount); !errors.Is(err, ErrInvalidAmount) {
			t.Fatalf("CustomPackage(%d) error = %v, want %v", amount, err, ErrInvalidAmount)
		}
	}
}

func TestComputeAdmissionRequiresReadyTenantPositiveBalanceAndVerifiedPrice(t *testing.T) {
	oneCredit := CreditMicros(1_000_000)
	if _, err := ComputeAdmission(oneCredit, 100_000_000, true, 1000, TenantReady); err != nil {
		t.Fatalf("one hour reserve at $0.10/hour should fit one credit: %v", err)
	}
	if _, err := ComputeAdmission(109_999, 100_000_000, true, 1000, TenantReady); !errors.Is(err, ErrInsufficientCredits) {
		t.Fatalf("under-reserved balance error = %v", err)
	}
	if got, err := ComputeAdmission(110_000, 100_000_000, true, 1000, TenantReady); err != nil || got.Reserved != 110_000 {
		t.Fatalf("exact reserve = %#v, %v", got, err)
	}
	if _, err := ComputeAdmission(oneCredit, 100_000_000, false, 1000, TenantReady); !errors.Is(err, ErrPriceUnverified) {
		t.Fatalf("unverified price error = %v", err)
	}
	if _, err := ComputeAdmission(oneCredit, 100_000_000, true, 1000, TenantProvisioning); !errors.Is(err, ErrTenantUnavailable) {
		t.Fatalf("provisioning state error = %v", err)
	}
	if _, err := ComputeAdmission(110_000, 100_000_000, true, 1000, TenantReady); err != nil {
		t.Fatalf("exact balance admission failed: %v", err)
	}
	if _, err := ComputeAdmission(0, 100_000_000, true, 1000, TenantReady); !errors.Is(err, ErrInsufficientCredits) {
		t.Fatalf("zero balance error=%v", err)
	}
	if _, err := ComputeAdmission(-1, 100_000_000, true, 1000, TenantReady); !errors.Is(err, ErrInsufficientCredits) {
		t.Fatalf("negative balance error=%v", err)
	}
}

func TestUsageChargeUsesFixedPointAndMarkup(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	credits, usd, err := UsageCharge(start, start.Add(time.Hour), 100_000_000, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if usd != 110_000_000 || credits != 110_000 {
		t.Fatalf("charge = %d nanos USD and %d credit micros, want 110000000 and 110000", usd, credits)
	}
}
