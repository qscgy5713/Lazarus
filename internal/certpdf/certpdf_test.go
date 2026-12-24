package certpdf

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestGeneratePDF(t *testing.T) {
	data := CertificateData{
		Hostname:      "prod-drill-node-1",
		GeneratedAt:   time.Now().UTC(),
		TotalTargets:  3,
		PassedTargets: 3,
		Eligible:      3,
		SLAPercentage: 100.0,
		Targets: []TargetAudit{
			{
				Name:            "prod-postgres",
				Passed:          true,
				Verdict:         "PASS",
				Stage:           "done",
				RestoreDuration: "1.2s",
				BackupSize:      "120 MB",
				ChecksPassed:    3,
				ChecksTotal:     3,
			},
			{
				Name:            "prod-mysql",
				Passed:          true,
				Stage:           "done",
				RestoreDuration: "800ms",
				BackupSize:      "45 MB",
				ChecksPassed:    2,
				ChecksTotal:     2,
			},
			{
				Name:            "prod-mongo",
				Passed:          true,
				Stage:           "done",
				RestoreDuration: "2.1s",
				BackupSize:      "320 MB",
				ChecksPassed:    1,
				ChecksTotal:     1,
			},
		},
	}

	pdfBytes := Generate(data)
	if len(pdfBytes) == 0 {
		t.Fatalf("Generate returned empty byte slice")
	}

	// Verify standard PDF header and trailer
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-1.4")) {
		t.Errorf("PDF output does not start with %%PDF-1.4 header")
	}

	content := string(pdfBytes)
	for _, expected := range []string{
		"LAZARUS DISASTER RECOVERY DRILL CERTIFICATE",
		"prod-drill-node-1",
		"prod-postgres",
		"prod-mysql",
		"prod-mongo",
		"CRYPTOGRAPHIC AUDIT SIGNATURE",
		"xref",
		"trailer",
		"%%EOF",
	} {
		if !strings.Contains(content, expected) {
			t.Errorf("PDF content missing expected token %q", expected)
		}
	}
	if strings.Contains(content, " Td ") {
		t.Errorf("PDF should use absolute Tm positioning instead of relative Td")
	}
}

func TestGeneratePDFOverflowAndASCIIEscaping(t *testing.T) {
	targets := make([]TargetAudit, 30)
	for i := range targets {
		targets[i] = TargetAudit{
			Name:            "very-long-production-database-name-exceeding-column-width",
			Passed:          true,
			Verdict:         "PASS",
			Stage:           "done",
			RestoreDuration: "1s",
			BackupSize:      "10 MB",
		}
	}
	content := string(Generate(CertificateData{
		Hostname:      "host",
		GeneratedAt:   time.Now().UTC(),
		TotalTargets:  30,
		PassedTargets: 30,
		Eligible:      30,
		SLAPercentage: 100.0,
		Targets:       targets,
	}))
	if !strings.Contains(content, `more target\(s\) omitted`) {
		t.Errorf("expected overflow omission notice in PDF")
	}
	if strings.Contains(content, "…") {
		t.Errorf("PDF Type1 Helvetica stream should not contain raw UTF-8 ellipsis")
	}
}

func TestGeneratePDFEligibleAllFailedVsAllMuted(t *testing.T) {
	allFailed := string(Generate(CertificateData{
		Hostname:      "host",
		GeneratedAt:   time.Now().UTC(),
		TotalTargets:  2,
		PassedTargets: 0,
		Eligible:      0, // omitted by caller
		SLAPercentage: 0,
		Targets: []TargetAudit{
			{Name: "db1", Passed: false, Verdict: "FAIL"},
			{Name: "db2", Passed: false, Verdict: "FAIL"},
		},
	}))
	if !strings.Contains(allFailed, "(NON-COMPLIANT)") {
		t.Errorf("expected all-failed certificate with omitted Eligible to render NON-COMPLIANT")
	}

	allMuted := string(Generate(CertificateData{
		Hostname:      "host",
		GeneratedAt:   time.Now().UTC(),
		TotalTargets:  2,
		PassedTargets: 0,
		Eligible:      0,
		SLAPercentage: 0,
		Targets: []TargetAudit{
			{Name: "db1", Passed: false, Verdict: "MUTED"},
			{Name: "db2", Passed: false, Verdict: "MUTED"},
		},
	}))
	if !strings.Contains(allMuted, "(NO DATA)") {
		t.Errorf("expected all-muted certificate to render NO DATA")
	}
}
