// Package certpdf generates native compliance audit certificates in standard PDF format.
package certpdf

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// TargetAudit summarizes one target for the certificate.
type TargetAudit struct {
	Name   string
	Passed bool
	// Verdict is the label printed in the table: PASS, FAIL, SLA MISS,
	// FALLBACK, OVERDUE or MUTED. Empty falls back to PASS/FAIL from Passed.
	Verdict         string
	Stage           string
	RestoreDuration string
	BackupSize      string
	BackupAge       string
	ChecksPassed    int
	ChecksTotal     int
	Error           string
}

// CertificateData contains information needed to render the DR certificate.
type CertificateData struct {
	Hostname      string
	GeneratedAt   time.Time
	TotalTargets  int
	PassedTargets int
	// Eligible is how many targets count toward the SLA rate (total minus
	// muted ones in planned maintenance). Zero renders as NO DATA.
	Eligible      int
	SLAPercentage float64
	Targets       []TargetAudit
}

// Generate renders CertificateData into a valid PDF 1.4 document.
func Generate(data CertificateData) []byte {
	eligible := data.Eligible
	if eligible == 0 && data.TotalTargets > 0 {
		if len(data.Targets) > 0 {
			for _, t := range data.Targets {
				if !strings.EqualFold(strings.TrimSpace(t.Verdict), "MUTED") {
					eligible++
				}
			}
		} else {
			eligible = data.TotalTargets
		}
	}

	// Calculate digital audit fingerprint (SHA-256)
	hasher := sha256.New()
	fmt.Fprintf(hasher, "%s|%s|%d|%d|%d|%.2f",
		data.Hostname,
		data.GeneratedAt.UTC().Format(time.RFC3339),
		data.TotalTargets,
		data.PassedTargets,
		eligible,
		data.SLAPercentage,
	)
	for _, t := range data.Targets {
		fmt.Fprintf(hasher, "|%s|%t|%s|%s|%s|%s|%d/%d",
			t.Name, t.Passed, t.Verdict, t.Stage, t.RestoreDuration, t.BackupSize, t.ChecksPassed, t.ChecksTotal)
	}
	certFingerprint := strings.ToUpper(hex.EncodeToString(hasher.Sum(nil)))

	var stream bytes.Buffer

	// Background & Certificate Borders
	// Top Header Banner
	fmt.Fprintf(&stream, "0.08 0.18 0.36 rg\n") // Navy Blue
	fmt.Fprintf(&stream, "30 710 552 52 re f\n")
	// Outer Border
	fmt.Fprintf(&stream, "0.15 0.25 0.45 RG 2 w\n")
	fmt.Fprintf(&stream, "30 30 552 732 re S\n")
	// Inner Border
	fmt.Fprintf(&stream, "0.85 0.88 0.92 RG 1 w\n")
	fmt.Fprintf(&stream, "35 35 542 722 re S\n")

	// Header Text
	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F2 18 Tf 1 1 1 rg 1 0 0 1 50 730 Tm (%s) Tj\n", escapePDF("LAZARUS DISASTER RECOVERY DRILL CERTIFICATE"))
	fmt.Fprintf(&stream, "ET\n")

	// Subtitle & Metadata
	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F1 9 Tf 0.3 0.35 0.45 rg 1 0 0 1 50 685 Tm (%s) Tj\n", escapePDF("OFFICIAL AUDIT ATTESTATION - AUTOMATED DATABASE RESTORATION PROOF"))
	fmt.Fprintf(&stream, "/F1 8 Tf 0.4 0.4 0.4 rg 1 0 0 1 50 670 Tm (%s) Tj\n", escapePDF(fmt.Sprintf("Audited Host: %s  |  Timestamp: %s  |  Standard: ISO 27001 / SOC 2 DR", data.Hostname, data.GeneratedAt.UTC().Format(time.RFC3339))))
	fmt.Fprintf(&stream, "ET\n")

	// Summary KPI Box
	fmt.Fprintf(&stream, "0.96 0.97 0.98 rg 50 595 512 60 re f\n")
	fmt.Fprintf(&stream, "0.82 0.85 0.90 RG 1 w 50 595 512 60 re S\n")

	statusWord := "COMPLIANT"
	if data.TotalTargets == 0 || eligible == 0 {
		statusWord = "NO DATA"
	} else if data.PassedTargets < eligible || data.SLAPercentage < 100.0 {
		statusWord = "NON-COMPLIANT"
	}

	slaText := "NO DATA"
	if eligible > 0 {
		slaText = fmt.Sprintf("%.1f%%", data.SLAPercentage)
	}

	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F2 10 Tf 0.2 0.25 0.3 rg 1 0 0 1 65 635 Tm (%s) Tj\n", escapePDF("TOTAL TARGETS"))
	fmt.Fprintf(&stream, "/F2 16 Tf 0.1 0.2 0.4 rg 1 0 0 1 65 610 Tm (%s) Tj\n", escapePDF(fmt.Sprintf("%d", data.TotalTargets)))

	fmt.Fprintf(&stream, "/F2 10 Tf 0.2 0.25 0.3 rg 1 0 0 1 180 635 Tm (%s) Tj\n", escapePDF("HEALTHY TARGETS"))
	fmt.Fprintf(&stream, "/F2 16 Tf 0.15 0.55 0.25 rg 1 0 0 1 180 610 Tm (%s) Tj\n", escapePDF(fmt.Sprintf("%d", data.PassedTargets)))

	fmt.Fprintf(&stream, "/F2 10 Tf 0.2 0.25 0.3 rg 1 0 0 1 310 635 Tm (%s) Tj\n", escapePDF("SLA COMPLIANCE RATE"))
	fmt.Fprintf(&stream, "/F2 16 Tf 0.1 0.2 0.4 rg 1 0 0 1 310 610 Tm (%s) Tj\n", escapePDF(slaText))

	fmt.Fprintf(&stream, "/F2 10 Tf 0.2 0.25 0.3 rg 1 0 0 1 450 635 Tm (%s) Tj\n", escapePDF("AUDIT STATUS"))
	if statusWord == "COMPLIANT" {
		fmt.Fprintf(&stream, "/F2 14 Tf 0.15 0.55 0.25 rg 1 0 0 1 450 610 Tm (%s) Tj\n", escapePDF(statusWord))
	} else {
		fmt.Fprintf(&stream, "/F2 14 Tf 0.75 0.15 0.15 rg 1 0 0 1 450 610 Tm (%s) Tj\n", escapePDF(statusWord))
	}
	fmt.Fprintf(&stream, "ET\n")

	// Table Section Header
	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F2 11 Tf 0.15 0.2 0.3 rg 1 0 0 1 50 570 Tm (%s) Tj\n", escapePDF("VERIFIED TARGET AUDIT TRAIL"))
	fmt.Fprintf(&stream, "ET\n")

	// Table Header Bar
	fmt.Fprintf(&stream, "0.18 0.28 0.45 rg 50 545 512 18 re f\n")
	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F2 8 Tf 1 1 1 rg\n")
	fmt.Fprintf(&stream, "1 0 0 1 60 550 Tm (%s) Tj\n", escapePDF("TARGET"))
	fmt.Fprintf(&stream, "1 0 0 1 170 550 Tm (%s) Tj\n", escapePDF("STATUS"))
	fmt.Fprintf(&stream, "1 0 0 1 240 550 Tm (%s) Tj\n", escapePDF("STAGE"))
	fmt.Fprintf(&stream, "1 0 0 1 310 550 Tm (%s) Tj\n", escapePDF("RESTORE TIME"))
	fmt.Fprintf(&stream, "1 0 0 1 400 550 Tm (%s) Tj\n", escapePDF("BACKUP SIZE"))
	fmt.Fprintf(&stream, "1 0 0 1 480 550 Tm (%s) Tj\n", escapePDF("CHECKS"))
	fmt.Fprintf(&stream, "ET\n")

	// Table Rows
	y := 528
	omitted := 0
	for i, t := range data.Targets {
		if y < 155 {
			omitted = len(data.Targets) - i
			break // Reserve bottom row for omission notice when overflowing 1 page
		}
		if i%2 == 1 {
			fmt.Fprintf(&stream, "0.97 0.98 0.99 rg 50 %d 512 16 re f\n", y-2)
		}
		fmt.Fprintf(&stream, "0.90 0.92 0.94 RG 0.5 w 50 %d 512 16 re S\n", y-2)

		targetStatus := t.Verdict
		if targetStatus == "" {
			if t.Passed {
				targetStatus = "PASS"
			} else {
				targetStatus = "FAIL"
			}
		}
		checksStr := fmt.Sprintf("%d/%d", t.ChecksPassed, t.ChecksTotal)
		if t.ChecksTotal == 0 {
			checksStr = "-"
		}

		fmt.Fprintf(&stream, "BT\n")
		fmt.Fprintf(&stream, "/F2 8 Tf 0.2 0.2 0.25 rg 1 0 0 1 60 %d Tm (%s) Tj\n", y+2, escapePDF(truncateStr(t.Name, 22)))

		switch targetStatus {
		case "PASS":
			fmt.Fprintf(&stream, "/F2 8 Tf 0.15 0.55 0.25 rg 1 0 0 1 170 %d Tm (%s) Tj\n", y+2, escapePDF(targetStatus))
		case "MUTED":
			fmt.Fprintf(&stream, "/F2 8 Tf 0.5 0.5 0.5 rg 1 0 0 1 170 %d Tm (%s) Tj\n", y+2, escapePDF(targetStatus))
		case "SLA MISS", "OVERDUE", "FALLBACK":
			fmt.Fprintf(&stream, "/F2 8 Tf 0.85 0.45 0.1 rg 1 0 0 1 170 %d Tm (%s) Tj\n", y+2, escapePDF(targetStatus))
		default: // FAIL
			fmt.Fprintf(&stream, "/F2 8 Tf 0.75 0.15 0.15 rg 1 0 0 1 170 %d Tm (%s) Tj\n", y+2, escapePDF(targetStatus))
		}

		fmt.Fprintf(&stream, "/F1 8 Tf 0.3 0.35 0.4 rg 1 0 0 1 240 %d Tm (%s) Tj\n", y+2, escapePDF(t.Stage))
		fmt.Fprintf(&stream, "/F1 8 Tf 0.3 0.35 0.4 rg 1 0 0 1 310 %d Tm (%s) Tj\n", y+2, escapePDF(t.RestoreDuration))
		fmt.Fprintf(&stream, "/F1 8 Tf 0.3 0.35 0.4 rg 1 0 0 1 400 %d Tm (%s) Tj\n", y+2, escapePDF(t.BackupSize))
		fmt.Fprintf(&stream, "/F1 8 Tf 0.3 0.35 0.4 rg 1 0 0 1 480 %d Tm (%s) Tj\n", y+2, escapePDF(checksStr))
		fmt.Fprintf(&stream, "ET\n")

		y -= 17
	}
	if omitted > 0 {
		fmt.Fprintf(&stream, "BT\n")
		fmt.Fprintf(&stream, "/F1 8 Tf 0.45 0.45 0.5 rg 1 0 0 1 60 %d Tm (%s) Tj\n", y+2,
			escapePDF(fmt.Sprintf("... and %d more target(s) omitted (export CSV for full ledger)", omitted)))
		fmt.Fprintf(&stream, "ET\n")
	}

	// Digital Signature & Audit Seal Box
	fmt.Fprintf(&stream, "0.96 0.97 0.98 rg 50 70 512 55 re f\n")
	fmt.Fprintf(&stream, "0.80 0.85 0.90 RG 1 w 50 70 512 55 re S\n")

	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F2 8 Tf 0.2 0.25 0.35 rg 1 0 0 1 60 108 Tm (%s) Tj\n", escapePDF("CRYPTOGRAPHIC AUDIT SIGNATURE (SHA-256):"))
	fmt.Fprintf(&stream, "/F1 7 Tf 0.3 0.3 0.3 rg 1 0 0 1 60 96 Tm (%s) Tj\n", escapePDF(certFingerprint))
	fmt.Fprintf(&stream, "/F1 7 Tf 0.4 0.45 0.5 rg 1 0 0 1 60 78 Tm (%s) Tj\n", escapePDF("This certificate validates that database restores were executed in isolated disposable sandboxes and verified via query assertions."))
	fmt.Fprintf(&stream, "ET\n")

	// Footer
	fmt.Fprintf(&stream, "BT\n")
	fmt.Fprintf(&stream, "/F1 7 Tf 0.5 0.5 0.5 rg 1 0 0 1 50 45 Tm (%s) Tj\n", escapePDF(fmt.Sprintf("Generated by Lazarus DR Engine | Verify at https://github.com/qscgy5713/Lazarus | %s", data.GeneratedAt.UTC().Format(time.RFC3339))))
	fmt.Fprintf(&stream, "ET\n")

	streamBytes := stream.Bytes()

	// PDF Structure Assembly
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")

	offsets := make([]int, 7) // 1-indexed (0 unused)

	// Object 1: Catalog
	offsets[1] = pdf.Len()
	pdf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	// Object 2: Pages
	offsets[2] = pdf.Len()
	pdf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	// Object 3: Page
	offsets[3] = pdf.Len()
	pdf.WriteString("3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R /F2 5 0 R >> >> /Contents 6 0 R >>\nendobj\n")

	// Object 4: Font F1 (Helvetica)
	offsets[4] = pdf.Len()
	pdf.WriteString("4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n")

	// Object 5: Font F2 (Helvetica-Bold)
	offsets[5] = pdf.Len()
	pdf.WriteString("5 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>\nendobj\n")

	// Object 6: Stream Content
	offsets[6] = pdf.Len()
	pdf.WriteString(fmt.Sprintf("6 0 obj\n<< /Length %d >>\nstream\n", len(streamBytes)))
	pdf.Write(streamBytes)
	pdf.WriteString("\nendstream\nendobj\n")

	// Xref Table
	xrefOffset := pdf.Len()
	pdf.WriteString("xref\n0 7\n")
	pdf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= 6; i++ {
		pdf.WriteString(fmt.Sprintf("%010d 00000 n \n", offsets[i]))
	}

	// Trailer
	pdf.WriteString(fmt.Sprintf("trailer\n<< /Size 7 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset))

	return pdf.Bytes()
}

// escapePDF encodes a string safely for a PDF Type1 Helvetica literal string.
// Standard Type1 Helvetica uses single-byte encoding, so non-ASCII runes and
// control characters are normalized to safe printable ASCII.
func escapePDF(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '(':
			b.WriteString(`\(`)
		case ')':
			b.WriteString(`\)`)
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			if r >= 0x20 && r <= 0x7e {
				b.WriteRune(r)
			} else {
				b.WriteByte('?')
			}
		}
	}
	return b.String()
}

func truncateStr(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}
