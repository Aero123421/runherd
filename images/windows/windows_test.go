package windows

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func readWindowFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func assertValidXML(t *testing.T, label string, data []byte) {
	t.Helper()
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("%s is not well-formed XML: %v", label, err)
		}
	}
}

func xmlEscape(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		panic(err)
	}
	return b.String()
}

func TestAutounattendXML(t *testing.T) {
	raw := readWindowFile(t, "autounattend.xml")
	assertValidXML(t, "autounattend.xml", []byte(raw))

	var doc struct {
		XMLName  xml.Name `xml:"urn:schemas-microsoft-com:unattend unattend"`
		Settings []struct {
			Pass       string `xml:"pass,attr"`
			Components []struct {
				Name     string `xml:"name,attr"`
				Key      string `xml:"ProductKey"`
				Accounts struct {
					AdminPassword struct {
						Value     string `xml:"Value"`
						PlainText bool   `xml:"PlainText"`
					} `xml:"AdministratorPassword"`
					LocalAccounts []struct {
						Name     string `xml:"Name"`
						Group    string `xml:"Group"`
						Password struct {
							Value     string `xml:"Value"`
							PlainText bool   `xml:"PlainText"`
						} `xml:"Password"`
					} `xml:"LocalAccounts>LocalAccount"`
				} `xml:"UserAccounts"`
				AutoLogon struct {
					Enabled  bool   `xml:"Enabled"`
					Username string `xml:"Username"`
					Password struct {
						Value     string `xml:"Value"`
						PlainText bool   `xml:"PlainText"`
					} `xml:"Password"`
				} `xml:"AutoLogon"`
			} `xml:"component"`
		} `xml:"settings"`
	}
	if err := xml.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("unmarshal autounattend.xml: %v", err)
	}

	var foundShellOobe, foundSpecialize bool
	for _, s := range doc.Settings {
		for _, c := range s.Components {
			if s.Pass == "specialize" && c.Name == "Microsoft-Windows-Shell-Setup" {
				foundSpecialize = true
				if c.Key != "{key}" {
					t.Errorf("ProductKey placeholder = %q, want {key}", c.Key)
				}
			}
			if s.Pass == "oobeSystem" && c.Name == "Microsoft-Windows-Shell-Setup" {
				foundShellOobe = true
				if c.Accounts.AdminPassword.Value != "{adminPassword}" {
					t.Errorf("AdministratorPassword = %q, want {adminPassword}", c.Accounts.AdminPassword.Value)
				}
				if len(c.Accounts.LocalAccounts) != 1 || c.Accounts.LocalAccounts[0].Name != "runner" {
					t.Fatalf("unexpected LocalAccounts: %+v", c.Accounts.LocalAccounts)
				}
				if c.Accounts.LocalAccounts[0].Password.Value != "{password}" {
					t.Errorf("runner password = %q, want {password}", c.Accounts.LocalAccounts[0].Password.Value)
				}
				if c.Accounts.AdminPassword.Value == c.Accounts.LocalAccounts[0].Password.Value {
					t.Error("Administrator and runner must not share the same password placeholder")
				}
				if !c.AutoLogon.Enabled || c.AutoLogon.Username != "runner" || c.AutoLogon.Password.Value != "{password}" {
					t.Errorf("unexpected AutoLogon: %+v", c.AutoLogon)
				}
			}
		}
	}
	if !foundSpecialize || !foundShellOobe {
		t.Fatalf("missing expected passes: specialize=%v oobeSystem=%v", foundSpecialize, foundShellOobe)
	}

	// Substituting values with XML metacharacters must stay well-formed and leave no placeholders.
	r := strings.NewReplacer(
		"{language}", xmlEscape("en-US"),
		"{key}", xmlEscape("AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"),
		"{adminPassword}", xmlEscape("Admin<Secret>&\"1"),
		"{password}", xmlEscape("Runner<Secret>&\"2"),
	)
	rendered := r.Replace(raw)
	assertValidXML(t, "rendered autounattend.xml", []byte(rendered))
	for _, p := range []string{"{language}", "{key}", "{adminPassword}", "{password}"} {
		if strings.Contains(rendered, p) {
			t.Errorf("rendered autounattend.xml still contains %s", p)
		}
	}

	// Empty product key removal path used by build.ps1.
	noKey := strings.Replace(rendered, "<ProductKey>AAAAA-BBBBB-CCCCC-DDDDD-EEEEE</ProductKey>", "", 1)
	assertValidXML(t, "rendered autounattend.xml without product key", []byte(noKey))
}

func TestBuildScriptHardening(t *testing.T) {
	ps := readWindowFile(t, "build.ps1")

	mustContain := map[string]string{
		"B-H3 ownership marker":                 "function Assert-OwnedWorkDirectory",
		"B-H3 reparse point check":              "function Assert-NotReparsePoint",
		"B-H3 marker file":                      ".runherd-image-work.json",
		"B-H3 recorded VM id cleanup":           "$existingMarker.vmId",
		"B-H3 record new VM id":                 "$marker.vmId = $vm.Id.ToString()",
		"B-H3 verify ownership before delete":   "Work directory $work ownership changed during build",
		"B-H3 reject refresh inside work":       "-Refresh cannot point inside the work directory",
		"B-M24 unique GUID hive name":           `$hiveName = "runherd-image-$(([guid]::NewGuid()).ToString('N'))"`,
		"B-M24 unload only recorded hive":       `$existingMarker.hiveName`,
		"B-M25 synchronous extend.ps1":          "-File C:\\runherd\\extend.ps1",
		"B-M25 capture errorlevel outside if":   `set "rc=%ERRORLEVEL%"`,
		"B-M25 diskpart wait and exit code":     "-NoNewWindow -Wait -PassThru",
		"B-M26 wait while task still running":   "while ($result -eq 0x41301)",
		"B-M26 reject non-zero task result":     "if ($result -ne 0)",
		"B-M26 boot confirmation status file":   `C:\runherd\start.status`,
		"S-M26 CSPRNG password generator":       "function New-RandomPassword",
		"S-M26 separate admin password":         "$adminPassword = New-RandomPassword 32",
		"S-M26 XML escape substitutions":        "[Security.SecurityElement]::Escape($adminPassword)",
		"S-M26 disable built-in admin by SID":   "S-1-5-21-*-500",
		"S-M26 move DefaultPassword to LSA":     "LsaStorePrivateData",
		"S-M26 remove Winlogon DefaultPassword": "Remove-ItemProperty -Path $winlogon -Name 'DefaultPassword'",
		"S-M26 remove UnattendGC":               `Windows\Panther\UnattendGC`,
		"S-M26 remove Sysprep unattend":         `Windows\System32\Sysprep\unattend*.xml`,
		"S-M26 verify sensitive cleanup":        "Sensitive unattended build artifact could not be removed",
		"verify Panther unattend wildcard":      `'Windows\Panther\unattend*.xml'`,
		"verify Panther logs wildcard":          `'Windows\Panther\*.log'`,
		"verify Panther xml wildcard":           `'Windows\Panther\*.xml'`,
		"verify Panther etl wildcard":           `'Windows\Panther\*.etl'`,
		"verify Sysprep Panther":                `'Windows\System32\Sysprep\Panther'`,
		"verify Sysprep unattend wildcard":      `'Windows\System32\Sysprep\unattend*.xml'`,
		"wildcard literal scan":                 `Get-ChildItem -LiteralPath $parent -Force -ErrorAction Stop`,
		"exact wildcard match":                  `Where-Object { $_.Name -like $leaf }`,
		"recursive unattend scan":               `Get-ChildItem -LiteralPath $dirPath -Recurse -Force -ErrorAction Stop`,
		"S-M26 warning omits password":          "(user runner; the password is not printed)",
		"Low ISO mount ownership flag":          "$mountedIso = $false",
		"Low conditional dismount":              "if ($mountedIso -and $Iso)",
		"Low optional ISO SHA-256":              "[string]$IsoSha256",
		"Low optional BuildTools thumbprint":    "[string]$BuildToolsThumbprint",
		"Low strict Authenticode verifier":      "function Test-MicrosoftAuthenticode",
		"Low RDN exact parser":                  "function Get-CertificateRdnValue",
		"Low Code Signing EKU check":            "1.3.6.1.5.5.7.3.3",
	}
	for label, needle := range mustContain {
		if !strings.Contains(ps, needle) {
			t.Errorf("%s: missing %q in build.ps1", label, needle)
		}
	}

	mustNotContain := map[string]string{
		"B-H3 unconditional VM path sweep":     `Get-VM | Where-Object { "$($_.Path)".StartsWith("$work\"`,
		"B-M24 hardcoded shared registry hive": `$root = 'HKLM\runherd-image'`,
		"B-M25 async diskpart":                 `start "" /b diskpart.exe`,
		"B-M25 silent extend noerr":            `extend noerr`,
		"S-M26 password in failure warning":    `password $password`,
		"S-M26 GUID-based password":            `$password = 'Rh-' + [guid]::NewGuid()`,
		"overwrite automatic Matches var":      `$matches = @(`,
		"Low unconditional ISO dismount":       `if ($Iso) { $null = Dismount-DiskImage`,
	}
	for label, needle := range mustNotContain {
		if strings.Contains(ps, needle) {
			t.Errorf("%s: unexpected %q in build.ps1", label, needle)
		}
	}
}

// TestBuildScriptDelimiters performs a basic PowerShell lexical check when pwsh is unavailable.
func TestBuildScriptDelimiters(t *testing.T) {
	ps := readWindowFile(t, "build.ps1")
	var stack []rune
	inSingle := false
	inDouble := false
	inSingleHere := false
	inDoubleHere := false
	inComment := false
	i := 0
	line := 1
	for i < len(ps) {
		ch := ps[i]
		if ch == '\n' {
			line++
			inComment = false
			i++
			continue
		}
		if inComment {
			i++
			continue
		}
		if inSingleHere {
			if (i == 0 || ps[i-1] == '\n') && strings.HasPrefix(ps[i:], "'@") {
				inSingleHere = false
				i += 2
				continue
			}
			i++
			continue
		}
		if inDoubleHere {
			if (i == 0 || ps[i-1] == '\n') && strings.HasPrefix(ps[i:], `"@`) {
				inDoubleHere = false
				i += 2
				continue
			}
			i++
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(ps) && ps[i+1] == '\'' {
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			if ch == '`' && i+1 < len(ps) {
				i += 2
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			i++
			continue
		}
		if ch == '#' {
			inComment = true
			i++
			continue
		}
		if strings.HasPrefix(ps[i:], "@'") {
			inSingleHere = true
			i += 2
			continue
		}
		if strings.HasPrefix(ps[i:], `@"`) {
			inDoubleHere = true
			i += 2
			continue
		}
		if ch == '\'' {
			inSingle = true
			i++
			continue
		}
		if ch == '"' {
			inDouble = true
			i++
			continue
		}
		switch ch {
		case '{', '(', '[':
			stack = append(stack, rune(ch))
		case '}', ')', ']':
			if len(stack) == 0 {
				t.Fatalf("line %d: unexpected closing %q", line, ch)
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if (ch == '}' && open != '{') || (ch == ')' && open != '(') || (ch == ']' && open != '[') {
				t.Fatalf("line %d: mismatched %q for %q", line, ch, open)
			}
		}
		i++
	}
	if inSingle || inDouble || inSingleHere || inDoubleHere {
		t.Fatalf("unterminated string/here-string at EOF (single=%v double=%v singleHere=%v doubleHere=%v)",
			inSingle, inDouble, inSingleHere, inDoubleHere)
	}
	if len(stack) != 0 {
		t.Fatalf("unclosed delimiters at EOF: %q", string(stack))
	}
}

func TestBuildScriptPowerShellSyntax(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("pwsh is not installed; skipping PowerShell AST parse check")
	}
	script := `$errors = $null; $tokens = $null; [void][System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path 'build.ps1').Path, [ref]$tokens, [ref]$errors); if ($errors) { $errors | ForEach-Object { Write-Error $_.ToString() }; exit 1 }`
	cmd := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pwsh parse failed: %v\n%s", err, out)
	}
}
