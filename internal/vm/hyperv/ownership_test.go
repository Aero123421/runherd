package hyperv

import (
	"encoding/json"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
)

func TestDestroyPreservesCorruptAndUnreadableRecords(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, recordPath string)
		wantErr string
	}{
		{
			name: "truncated json",
			prepare: func(t *testing.T, recordPath string) {
				if err := os.WriteFile(recordPath, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "cannot parse",
		},
		{
			name: "missing ipv4 address",
			prepare: func(t *testing.T, recordPath string) {
				if err := os.WriteFile(recordPath, []byte(`{"vm_id":"`+testGUID1+`","owner":"tok"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "invalid IPv4",
		},
		{
			name: "invalid guid",
			prepare: func(t *testing.T, recordPath string) {
				if err := os.WriteFile(recordPath, []byte(`{"address":"127.77.0.10","vm_id":"not-a-guid","owner":"tok"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "invalid VM GUID",
		},
		{
			name: "unreadable directory as vm.json",
			prepare: func(t *testing.T, recordPath string) {
				if err := os.Mkdir(recordPath, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "cannot read",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, m := testBackend(t)
			const id = "vm-1"
			dir := b.path("vms", id)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			disk := filepath.Join(dir, "disk.vhdx")
			if err := os.WriteFile(disk, []byte("test sentinel, not a real disk"), 0o600); err != nil {
				t.Fatal(err)
			}
			recordPath := filepath.Join(dir, "vm.json")
			tc.prepare(t, recordPath)

			b = openBackend(t, b.Options, m)
			row := listedVM{ID: testGUID1, Name: prefix + id, Path: dir, Disks: []string{disk}, Notes: ownerNote(id, "test-owner"), State: 2}
			payload, err := json.Marshal(map[string]any{"vms": []listedVM{row}})
			if err != nil {
				t.Fatal(err)
			}
			m.answer(t, "list", string(payload))
			states, err := b.List(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(states) != 1 || states[0].ID != id || !states[0].Running {
				t.Fatalf("unexpected states for running VM with corrupt record: %v", states)
			}

			// Even if a destroy response returns null or {}, corrupt records must keep disks safe.
			m.answer(t, "destroy", "null")
			err = b.Destroy(t.Context(), id)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Destroy() err = %v, want substring %q", err, tc.wantErr)
			}
			if len(m.requests(t, "destroy")) != 0 {
				t.Fatalf("destroy script should not be called for corrupt record: %s", m.requests(t, "destroy"))
			}
			if _, statErr := os.Stat(disk); statErr != nil {
				t.Fatalf("disk sentinel lost with %s: %v", tc.name, statErr)
			}
			if _, statErr := os.Stat(recordPath); statErr != nil {
				t.Fatalf("vm.json lost with %s: %v", tc.name, statErr)
			}
		})
	}
}

func TestDestroyRejectsRuntimeCorruptRecord(t *testing.T) {
	b, m := testBackend(t)
	const id = "vm-1"
	writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
	disk := b.path("vms", id, "disk.vhdx")
	if err := os.WriteFile(disk, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.path("vms", id, "vm.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.answer(t, "destroy", `{"status":"absent"}`)
	err := b.Destroy(t.Context(), id)
	if err == nil || !strings.Contains(err.Error(), "cannot parse") {
		t.Fatalf("Destroy() err = %v, want parse error", err)
	}
	if len(m.requests(t, "destroy")) != 0 {
		t.Fatalf("destroy script was called despite runtime corrupt record")
	}
	if _, statErr := os.Stat(disk); statErr != nil {
		t.Fatalf("disk sentinel lost: %v", statErr)
	}
}

func TestDestroyRequiresAffirmativeStatus(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response string
		wantErr  string
	}{
		{name: "null", response: "null", wantErr: "did not confirm"},
		{name: "empty object", response: "{}", wantErr: "did not confirm"},
		{name: "unverified", response: `{"status":"unverified"}`, wantErr: "unexpected Hyper-V destroy status"},
		{name: "incomplete", response: `{"status":"incomplete"}`, wantErr: "unexpected Hyper-V destroy status"},
		{name: "error", response: `!refusing to remove 'runherd-vm-1': unverified VM holds disk`, wantErr: "unverified VM holds disk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, m := testBackend(t)
			const id = "vm-1"
			writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
			disk := b.path("vms", id, "disk.vhdx")
			if err := os.WriteFile(disk, []byte("sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			m.answer(t, "destroy", tc.response)
			err := b.Destroy(t.Context(), id)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Destroy() err = %v, want substring %q", err, tc.wantErr)
			}
			if _, statErr := os.Stat(disk); statErr != nil {
				t.Fatalf("disk sentinel lost for response %s: %v", tc.response, statErr)
			}
			if _, ok := b.record(id); !ok {
				t.Fatalf("record forgotten despite failed destroy confirmation")
			}
		})
	}
}

func TestDestroyCleansUpTrulyUnregisteredResources(t *testing.T) {
	t.Run("leftover dir without vm.json", func(t *testing.T) {
		b, m := testBackend(t)
		const id = "orphan"
		dir := b.path("vms", id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "disk.vhdx"), []byte("unregistered"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.answer(t, "destroy", `{"status":"absent"}`)
		if err := b.Destroy(t.Context(), id); err != nil {
			t.Fatalf("Destroy() failed for unregistered directory: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("unregistered directory still exists: %v", err)
		}
	})

	t.Run("record whose vm is affirmatively absent", func(t *testing.T) {
		b, m := testBackend(t)
		const id = "gone"
		writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.15"), VMID: testGUID1, Owner: "tok"})
		m.answer(t, "destroy", `{"status":"absent"}`)
		if err := b.Destroy(t.Context(), id); err != nil {
			t.Fatalf("Destroy() failed for absent VM: %v", err)
		}
		if _, err := os.Stat(b.path("vms", id)); !os.IsNotExist(err) {
			t.Fatalf("directory for absent VM still exists: %v", err)
		}
		if _, ok := b.record(id); ok {
			t.Fatalf("record still in memory after confirmed absence")
		}
	})
}

func TestListAndDestroyWithReimportedGUID(t *testing.T) {
	b, m := testBackend(t)
	const id = "reimported"
	writeRecord(t, b, id, record{Address: netip.MustParseAddr("127.77.0.18"), VMID: testGUID1, Owner: "tok"})
	dir := b.path("vms", id)
	disk := filepath.Join(dir, "disk.vhdx")
	if err := os.WriteFile(disk, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Simulate VM re-imported with a new GUID while keeping the same directory and disk.
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID:    testGUID2,
			Name:  "renamed-reimported",
			State: 2,
			Path:  dir,
			Disks: []string{disk},
			Notes: ownerNote(id, "tok"),
		}},
	}))
	states, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].ID != id || !states[0].Running {
		t.Fatalf("expected reimported VM holding dir/disk to report running, got %v", states)
	}
	if r, ok := b.record(id); !ok || r.VMID != testGUID1 {
		t.Fatalf("must not backfill unverified GUID change, got %+v", r)
	}
	m.answer(t, "destroy", `!refusing to remove 'runherd-reimported': unverified VM `+testGUID2)
	if err := b.Destroy(t.Context(), id); err == nil {
		t.Fatal("Destroy() succeeded despite unverified reimported VM")
	}
	if _, statErr := os.Stat(disk); statErr != nil {
		t.Fatalf("disk sentinel lost after GUID change: %v", statErr)
	}
}

func TestPathWithinNoSiblingPrefix(t *testing.T) {
	if !isPathWithin(`\\?\C:\Data\hyperv\vms\vm-1\runherd-vm-1\disk.vhdx`, `C:\Data\hyperv\vms\vm-1`) {
		t.Error("expected nested disk path to match directory")
	}
	if !isPathWithin(`C:\Data\hyperv\vms\vm-1`, `c:/data/hyperv/vms/vm-1/`) {
		t.Error("expected exact directory match")
	}
	if isPathWithin(`C:\Data\hyperv\vms\vm-10\disk.vhdx`, `C:\Data\hyperv\vms\vm-1`) {
		t.Error("sibling directory prefix matched erroneously")
	}
}

func TestInvalidGUIDRecordReservesAddress(t *testing.T) {
	b, m := testBackend(t, func(o *Options) { o.Network.Subnet = "127.77.0.0/29" })
	dir := b.path("vms", "corrupt")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), []byte(`{"address":"127.77.0.2","vm_id":"bad-guid","owner":"tok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	for _, id := range []string{"a", "b", "c", "d"} {
		r, err := b.create(id, "")
		if err != nil {
			t.Fatal(id, err)
		}
		if r.Address == netip.MustParseAddr("127.77.0.2") {
			t.Fatalf("reused address reserved by corrupt-GUID record")
		}
	}
	if _, err := b.create("e", ""); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("expected subnet exhaustion after corrupt-GUID reservation, got %v", err)
	}
}

func TestInvalidGUIDRecordSkippedByEnforceAndYield(t *testing.T) {
	b, m := testBackend(t, func(o *Options) { o.Network.Subnet = "127.77.0.0/29" })
	corruptDir := b.path("vms", "corrupt")
	if err := os.Mkdir(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "vm.json"), []byte(`{"address":"127.77.0.2","base":"img@1","vm_id":"bad-guid","owner":"tok","local_dns":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)

	// Reservations stay intact even though the record is marked broken.
	if r, ok := b.record("corrupt"); !ok || r.Address != netip.MustParseAddr("127.77.0.2") || r.Base != "img@1" {
		t.Fatalf("expected corrupt record to retain address and base reservations, got %+v (ok=%v)", r, ok)
	}
	if b.recordError("corrupt") == nil {
		t.Fatal("expected corrupt record in b.broken")
	}

	// With only the broken record, Configure must fail closed without targeting it,
	// while Yield still skips the broken record.
	if err := b.Configure(t.Context(), api.Reach{}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("Configure() with broken record = %v, want error naming corrupt", err)
	}
	if got := m.requests(t, "protect"); len(got) != 0 {
		t.Fatalf("protect called for broken record: %s", got)
	}
	if err := b.Yield(t.Context(), true); err != nil {
		t.Fatalf("Yield() poisoned by broken record: %v", err)
	}
	if got := m.requests(t, "yield"); len(got) != 0 {
		t.Fatalf("yield called for broken record: %s", got)
	}

	// With healthy local-DNS and direct-DNS VMs alongside the broken record,
	// healthy VMs still get updated rules, the broken VM is never targeted,
	// enforced caches are NOT marked complete, and Configure returns an error.
	writeRecord(t, b, "healthy-local", record{Address: netip.MustParseAddr("127.77.0.3"), VMID: testGUID1, Owner: "tok-l", LocalDNS: true})
	writeRecord(t, b, "healthy-direct", record{Address: netip.MustParseAddr("127.77.0.4"), VMID: testGUID2, Owner: "tok-d", LocalDNS: false})
	if err := b.Configure(t.Context(), api.Reach{Block: prefixes("130.92.0.0/16")}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("Configure() with healthy + broken VMs = %v, want error naming corrupt", err)
	}
	protectReqs := m.requests(t, "protect")
	if len(protectReqs) != 2 {
		t.Fatalf("expected 2 protect requests (healthy VMs only), got %d: %s", len(protectReqs), protectReqs)
	}
	seenProtect := map[string]bool{}
	for _, raw := range protectReqs {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.Name == "runherd-corrupt" {
			t.Fatalf("protect targeted broken record: %+v", pr.vmTarget)
		}
		src := "127.77.0.3"
		if pr.Name == "runherd-healthy-direct" {
			src = "127.77.0.4"
		}
		if !verdict(t, pr.Rules, packet{outbound, "TCP", src, "140.82.121.4", 50000, 443}) {
			t.Errorf("healthy VM %s lost normal outbound rule", pr.Name)
		}
		if verdict(t, pr.Rules, packet{outbound, "TCP", src, "130.92.1.1", 50000, 443}) {
			t.Errorf("healthy VM %s lost block rule", pr.Name)
		}
		seenProtect[pr.Name] = true
	}
	if !seenProtect["runherd-healthy-local"] || !seenProtect["runherd-healthy-direct"] {
		t.Fatalf("missing healthy VM in protect calls: %v", seenProtect)
	}
	b.mu.Lock()
	enforcedLocal, enforcedDirect := b.enforcedLocal != nil, b.enforcedDirect != nil
	b.mu.Unlock()
	if enforcedLocal || enforcedDirect {
		t.Fatalf("expected enforced policies NOT recorded while broken record exists: local=%v direct=%v", enforcedLocal, enforcedDirect)
	}
	// Repeating Configure with the same reach still reports the broken record (no false success).
	if err := b.Configure(t.Context(), api.Reach{Block: prefixes("130.92.0.0/16")}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("repeated Configure() with broken record = %v, want error naming corrupt", err)
	}

	if err := b.Yield(t.Context(), true); err != nil {
		t.Fatalf("Yield() failed with healthy + broken VMs: %v", err)
	}
	yieldReqs := m.requests(t, "yield")
	if len(yieldReqs) != 1 {
		t.Fatalf("expected 1 yield request, got %d", len(yieldReqs))
	}
	var yr struct {
		Weight  int        `json:"weight"`
		Targets []vmTarget `json:"targets"`
	}
	if err := json.Unmarshal(yieldReqs[0], &yr); err != nil {
		t.Fatal(err)
	}
	if yr.Weight != 1 || len(yr.Targets) != 2 {
		t.Fatalf("unexpected yield request: %+v", yr)
	}
	for _, tgt := range yr.Targets {
		if tgt.Name == "runherd-corrupt" || tgt.ID == "bad-guid" {
			t.Fatalf("yield targeted broken record: %+v", tgt)
		}
	}
}

func TestListMissingRecordWithReferencingRunherdV1VM(t *testing.T) {
	b, m := testBackend(t)
	mkDir := func(id string) (string, string) {
		dir := b.path("vms", id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		disk := filepath.Join(dir, "disk.vhdx")
		if err := os.WriteFile(disk, []byte("sentinel"), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, disk
	}
	stoppedV1Dir, stoppedV1Disk := mkDir("v1-stopped")
	runningV1Dir, runningV1Disk := mkDir("v1-running")
	renamedV1Dir, renamedV1Disk := mkDir("v1-renamed")
	legacyDir, legacyDisk := mkDir("legacy-stopped")
	mkDir("truly-orphan")

	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{
			{
				ID: testGUID1, Name: "runherd-v1-stopped", State: 3,
				Path: stoppedV1Dir, Disks: []string{stoppedV1Disk},
				Notes: ownerNote("v1-stopped", "tok-1"),
			},
			{
				ID: testGUID2, Name: "runherd-v1-running", State: 2,
				Path: runningV1Dir, Disks: []string{runningV1Disk},
				Notes: ownerNote("v1-running", "tok-2"),
			},
			{
				ID: "33333333-4444-5555-6666-777777777777", Name: "runherd-other-name", State: 3,
				Path: renamedV1Dir, Disks: []string{renamedV1Disk},
				Notes: ownerNote("v1-renamed", "tok-3"),
			},
			{
				ID: "44444444-5555-6666-7777-888888888888", Name: "runherd-legacy-stopped", State: 3,
				Path: legacyDir, Disks: []string{legacyDisk},
			},
		},
	}))

	got, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []vm.State{
		{ID: "legacy-stopped", Running: false, Written: int64(len("sentinel"))},
		{ID: "truly-orphan", Running: false, Written: int64(len("sentinel"))},
		{ID: "v1-renamed", Running: true, Written: int64(len("sentinel"))},
		{ID: "v1-running", Running: true, Written: int64(len("sentinel"))},
		{ID: "v1-stopped", Running: true, Written: int64(len("sentinel"))},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, id := range []string{"v1-stopped", "v1-running", "v1-renamed", "legacy-stopped", "truly-orphan"} {
		if _, ok := b.record(id); ok {
			t.Errorf("must not adopt missing-vm.json VM %s", id)
		}
		if _, statErr := os.Stat(filepath.Join(b.path("vms", id), "disk.vhdx")); statErr != nil {
			t.Errorf("disk sentinel lost for %s: %v", id, statErr)
		}
	}
}

func TestScriptHardeningContracts(t *testing.T) {
	// Must never swallow CIM errors when collecting VM ownership metadata.
	for _, forbidden := range []string{
		"Msvm_VirtualSystemSettingData -ErrorAction SilentlyContinue",
		"Msvm_StorageAllocationSettingData -ErrorAction SilentlyContinue",
		"Get-VM -Id $vm.Id -ErrorAction SilentlyContinue",
		"Get-VM -Id $found.id -ErrorAction SilentlyContinue",
		"Stop-Process -Id $found.processId",
		"if (-not $off -and $lastErr) { throw $lastErr }",
	} {
		if strings.Contains(script, forbidden) {
			t.Errorf("script.ps1 still contains unsafe pattern: %s", forbidden)
		}
	}

	for _, required := range []string{
		// CIM metadata queries fail closed with -ErrorAction Stop.
		"Msvm_VirtualSystemSettingData -ErrorAction Stop",
		"Msvm_StorageAllocationSettingData -ErrorAction Stop",
		"Get-CimInstance -Namespace $hyperv -ClassName Msvm_ComputerSystem -Filter \"Name = '$guid'\" -ErrorAction Stop",
		"Get-CimInstance -Namespace $hyperv -ClassName Msvm_ComputerSystem -Filter \"ElementName = '$escaped'\" -ErrorAction Stop",
		"Get-CimInstance -Namespace $hyperv -Query $query -ErrorAction Stop",
		"function Get-VMInfoIfPresent($cs)",
		"function Assert-NoReferencingVM($a)",
		"function Test-PathWithinDir([string]$path, [string]$dir)",
		"function Test-AnyDiskWithinDir($disks, [string]$dir, [string]$diskPath)",
		// H18: list falls back to Get-AllVMs for unmatched dirs, notes, and note prefixes.
		"$unmatchedDirs",
		"$unmatchedNotes",
		"$unmatchedNotePrefixes",
		"if ($unmatchedDirs.Count -gt 0 -or $unmatchedNotes.Count -gt 0 -or $unmatchedNotePrefixes.Count -gt 0)",
		"function Test-NotePrefix([string]$notes, [string]$prefix)",
		"function Get-TargetVMId($a)",
		"Test-NotePrefix $info.notes \"runherd:v1:id=$($targetId):\"",
		// M20 & Low #13: verify worker process identity before termination and throw on timeout.
		"function Stop-VMWorkerProcess([string]$vmId, [int]$workerPid)",
		"Get-CimInstance -ClassName Win32_Process -Filter \"ProcessId = $workerPid\" -ErrorAction Stop",
		"$wmiProc.Name -ine 'vmwp.exe'",
		"$guidPattern",
		"CreationDate",
		"StartTime",
		"Stop-Process -InputObject $proc -Force -ErrorAction Stop",
		"did not stop within 10s after terminating worker process",
		// Partial creation safety in start catch block.
		"$newVMAttempted = $false",
		"$newVMAttempted = $true",
		"$vmRemoved = $false",
		"Get-VM -Id $vmId -ErrorAction Stop",
		// Affirmative destroy verification and status distinction.
		"Get-VM -Id $found.id -ErrorAction Stop",
		"Remove-VM -VM $vm -Force -ErrorAction Stop",
		"Assert-NoReferencingVM $a",
		"@{ status = $status }",
		"$status = 'removed'",
		"$status = 'absent'",
		// Set-PortRule single-element array safety, weight bounds and slot exhaustion checks.
		"$ruleList = @($rules | Where-Object { $null -ne $_ })",
		"$old = @(Get-PortRule $port | Where-Object { $null -ne $_ })",
		"LocalPort = $a.port; RemoteAddress = $a.subnet; InterfaceAlias = $adapter.Name",
		"if ($old.Count -gt 0)",
		"if ($ruleList.Count -gt 1000)",
		"if (-not $slot)",
		"if ($weight -gt 65535 -or ($ruleList.Count -gt 0 -and ($weight - $ruleList.Count + 1) -lt $slotBase))",
		"[int][Math]::Floor([double]$_.Weight / 1000)",
	} {
		if !strings.Contains(script, required) {
			t.Errorf("script.ps1 missing hardening safeguard: %s", required)
		}
	}
}

func TestListRejectsIncompleteResponses(t *testing.T) {
	t.Run("malformed list envelopes", func(t *testing.T) {
		for _, body := range []string{
			"null",
			"{}",
			`{"vms":null}`,
			`{"vms":[null]}`,
			`{"vms":[{"id":""}]}`,
			`{"vms":[{"id":"not-a-guid"}]}`,
			`{"vms":[]}`,
		} {
			t.Run(body, func(t *testing.T) {
				b, m := testBackend(t)
				writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
				m.answer(t, "list", body)
				got, err := b.List(t.Context())
				if body == `{"vms":[]}` {
					if err != nil {
						t.Fatalf("unexpected error for empty array: %v", err)
					}
					if len(got) != 1 || got[0].ID != "vm-1" || got[0].Running {
						t.Fatalf("unexpected states for empty array: %+v", got)
					}
					return
				}
				if err == nil {
					t.Fatalf("expected error for incomplete list response %s, got %+v", body, got)
				}
			})
		}
	})

	t.Run("missing path metadata for known VM", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, b *Backend, m *machineForTest)
			row   listedVM
		}{
			{
				name: "guid record running",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
				},
				row: listedVM{ID: testGUID1, Name: "renamed", State: 2, Notes: ownerNote("vm-1", "tok")},
			},
			{
				name: "guid record stopped",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
				},
				row: listedVM{ID: testGUID1, Name: "runherd-vm-1", State: 3},
			},
			{
				name: "no-guid record",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), Owner: "tok"})
				},
				row: listedVM{ID: testGUID1, Name: "runherd-vm-1", State: 2},
			},
			{
				name: "missing vm.json dir",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					if err := os.Mkdir(b.path("vms", "vm-1"), 0o700); err != nil {
						t.Fatal(err)
					}
				},
				row: listedVM{ID: testGUID1, Name: "runherd-vm-1", State: 2},
			},
			{
				name: "broken record dir",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					dir := b.path("vms", "vm-1")
					if err := os.Mkdir(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "vm.json"), []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
				row: listedVM{ID: testGUID1, Name: "runherd-vm-1", State: 2},
			},
			{
				name: "renamed reimported referencing disk without path",
				setup: func(t *testing.T, b *Backend, _ *machineForTest) {
					writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
				},
				row: listedVM{ID: testGUID2, Name: "renamed", State: 3},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b, m := testBackend(t)
				tc.setup(t, b, m)
				if tc.name == "renamed reimported referencing disk without path" {
					tc.row.Disks = []string{b.path("vms", "vm-1", "disk.vhdx")}
				}
				b = openBackend(t, b.Options, m)
				m.answer(t, "list", asJSON(t, map[string]any{"vms": []listedVM{tc.row}}))
				got, err := b.List(t.Context())
				if err == nil {
					t.Fatalf("expected error for missing path metadata (%s), got %+v", tc.name, got)
				}
			})
		}
	})

	t.Run("unreadable vms dir fails list", func(t *testing.T) {
		b, m := testBackend(t)
		if err := os.Remove(b.path("vms")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(b.path("vms"), []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.answer(t, "list", `{"vms":[]}`)
		if _, err := b.List(t.Context()); err == nil {
			t.Fatal("expected error when vms directory cannot be read")
		}
	})
}

func TestListSendsDirsForReimportedRenamedVM(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "with-guid", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-1"})
	writeRecord(t, b, "no-guid", record{Address: netip.MustParseAddr("127.77.0.11"), Owner: "tok-2"})
	if err := os.Mkdir(b.path("vms", "orphan"), 0o700); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{
			{
				ID: testGUID2, Name: "custom-name-1", State: 2,
				Path:  b.path("vms", "with-guid"),
				Notes: ownerNote("with-guid", "tok-1"),
			},
			{
				ID: "33333333-4444-5555-6666-777777777777", Name: "custom-name-2", State: 2,
				Path:  "/other/hyperv/custom-name-2",
				Disks: []string{b.path("vms", "no-guid", "disk.vhdx")},
			},
		},
	}))
	got, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []vm.State{
		{ID: "no-guid", Running: true},
		{ID: "orphan", Running: false},
		{ID: "with-guid", Running: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if r, ok := b.record("with-guid"); !ok || r.VMID != testGUID1 {
		t.Fatalf("must not backfill unverified GUID change: %+v", r)
	}
	if r, ok := b.record("no-guid"); !ok || r.VMID != "" {
		t.Fatalf("must not adopt renamed VM without GUID: %+v", r)
	}
	reqs := m.requests(t, "list")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 list request, got %d", len(reqs))
	}
	var lr struct {
		IDs   []string `json:"ids"`
		Names []string `json:"names"`
		Dirs  []string `json:"dirs"`
	}
	if err := json.Unmarshal(reqs[0], &lr); err != nil {
		t.Fatal(err)
	}
	wantDirs := []string{b.path("vms", "no-guid"), b.path("vms", "orphan"), b.path("vms", "with-guid")}
	if !slices.Equal(lr.Dirs, wantDirs) {
		t.Fatalf("list dirs = %v, want %v", lr.Dirs, wantDirs)
	}
}

func TestRelativeDirNormalized(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	m := &machineForTest{dir: t.TempDir(), list: []adapter{lan, inner}, uplink: 7}
	m.answer(t, "destroy", `{"status":"absent"}`)
	o := Options{Dir: filepath.Join(".", "state"), Images: &files{dir: t.TempDir()}, Network: config.AgentNetwork{Subnet: testSubnet}, Log: slog.New(slog.DiscardHandler)}
	b := openBackend(t, o, m)
	wantDir := filepath.Join(root, "state")
	if b.Options.Dir != wantDir {
		t.Fatalf("Options.Dir = %q, want %q", b.Options.Dir, wantDir)
	}
	writeRecord(t, b, "vm-1", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok"})
	absVMDir := filepath.Join(wantDir, "hyperv", "vms", "vm-1")
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{{
			ID: testGUID1, Name: "runherd-vm-1", State: 2,
			Path:  filepath.Join(absVMDir, "runherd-vm-1"),
			Disks: []string{filepath.Join(absVMDir, "disk.vhdx")},
			Notes: ownerNote("vm-1", "tok"),
		}},
	}))
	states, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || states[0].ID != "vm-1" || !states[0].Running {
		t.Fatalf("relative dir failed to match absolute VM path: %+v", states)
	}
}

func TestDestroyRecoversFromTemporaryRecordError(t *testing.T) {
	b, m := testBackend(t)
	const id = "vm-1"
	valid := record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok", Base: "linux-x64@old.vhdx"}
	writeRecord(t, b, id, valid)
	recordPath := b.path("vms", id, "vm.json")
	validBytes, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	disk := b.path("vms", id, "disk.vhdx")
	if err := os.WriteFile(disk, []byte("sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate transient unreadable/corrupt vm.json during Destroy.
	if err := os.WriteFile(recordPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Destroy(t.Context(), id); err == nil || !strings.Contains(err.Error(), "cannot parse") {
		t.Fatalf("expected parse error during transient failure, got %v", err)
	}
	if b.recordError(id) == nil {
		t.Fatal("expected record recorded in b.broken")
	}

	// Deleting vm.json while broken must NOT downgrade to an unregistered orphan.
	if err := os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	if err := b.Destroy(t.Context(), id); err == nil || !strings.Contains(err.Error(), "cannot parse") {
		t.Fatalf("expected broken record protection when vm.json vanished, got %v", err)
	}
	if len(m.requests(t, "destroy")) != 0 {
		t.Fatalf("destroy must not run while broken record is missing")
	}

	// Once vm.json is valid again, Destroy recovers, clears b.broken, and uses the recovered identity.
	if err := os.WriteFile(recordPath, validBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	m.answer(t, "destroy", `!transient hyperv error`)
	if err := b.Destroy(t.Context(), id); err == nil || !strings.Contains(err.Error(), "transient hyperv error") {
		t.Fatalf("expected destroy call error after record recovery, got %v", err)
	}
	if b.recordError(id) != nil {
		t.Fatal("expected b.broken cleared once valid vm.json was read back")
	}
	if got, ok := b.record(id); !ok || got != valid {
		t.Fatalf("recovered record = %+v (ok=%v), want %+v", got, ok, valid)
	}
	var dr destroyRequest
	if err := json.Unmarshal(m.requests(t, "destroy")[0], &dr); err != nil {
		t.Fatal(err)
	}
	if dr.ID != testGUID1 || dr.Notes != ownerNote(id, "tok") {
		t.Fatalf("destroy after recovery used wrong identity: %+v", dr)
	}

	m.answer(t, "destroy", `{"status":"removed"}`)
	if err := b.Destroy(t.Context(), id); err != nil {
		t.Fatalf("Destroy() failed after recovery: %v", err)
	}
	if _, err := os.Stat(b.path("vms", id)); !os.IsNotExist(err) {
		t.Fatalf("expected directory removed after confirmed destroy: %v", err)
	}
}

func TestListAndDestroyAfterMoveVMStorage(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "moved-guid", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-1"})
	writeRecord(t, b, "moved-noguid", record{Address: netip.MustParseAddr("127.77.0.11"), Owner: "tok-2"})
	writeRecord(t, b, "moved-stopped", record{Address: netip.MustParseAddr("127.77.0.12"), VMID: "33333333-4444-5555-6666-777777777777", Owner: "tok-3"})
	for _, id := range []string{"moved-broken", "moved-missing"} {
		if err := os.Mkdir(b.path("vms", id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(b.path("vms", "moved-broken", "vm.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)

	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{
			{
				ID: testGUID1, Name: "renamed-moved-1", State: 2,
				Path:  `/new-storage/moved-1`,
				Disks: []string{`/new-storage/moved-1/disk.vhdx`},
				Notes: ownerNote("moved-guid", "tok-1"),
			},
			{
				ID: testGUID2, Name: "renamed-moved-2", State: 2,
				Path:  `/new-storage/moved-2`,
				Disks: []string{`/new-storage/moved-2/disk.vhdx`},
				Notes: ownerNote("moved-noguid", "tok-2"),
			},
			{
				ID: "33333333-4444-5555-6666-777777777777", Name: "runherd-moved-stopped", State: 3,
				Path:  `/new-storage/moved-3`,
				Disks: []string{`/new-storage/moved-3/disk.vhdx`},
				Notes: ownerNote("moved-stopped", "tok-3"),
			},
			{
				ID: "44444444-5555-6666-7777-888888888888", Name: "custom-broken", State: 2,
				Path:  `/new-storage/moved-broken`,
				Disks: []string{`/new-storage/moved-broken/disk.vhdx`},
				Notes: ownerNote("moved-broken", "tok-b"),
			},
			{
				ID: "55555555-6666-7777-8888-999999999999", Name: "custom-missing", State: 2,
				Path:  `/new-storage/moved-missing`,
				Disks: []string{`/new-storage/moved-missing/disk.vhdx`},
				Notes: ownerNote("moved-missing", "tok-m"),
			},
		},
	}))

	got, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []vm.State{
		{ID: "moved-broken", Running: true},
		{ID: "moved-guid", Running: true},
		{ID: "moved-missing", Running: true},
		{ID: "moved-noguid", Running: true},
		{ID: "moved-stopped", Running: false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// Moved VM without recorded GUID must NOT be adopted/backfilled without path proof.
	if r, ok := b.record("moved-noguid"); !ok || r.VMID != "" {
		t.Fatalf("must not backfill VMID for moved VM without path proof: %+v", r)
	}
	// verifyListedOwnership must still reject moved VM (forbidding destructive operations).
	movedRow := listedVM{
		ID: testGUID1, Name: "renamed-moved-1", State: 2,
		Path:  `/new-storage/moved-1`,
		Disks: []string{`/new-storage/moved-1/disk.vhdx`},
		Notes: ownerNote("moved-guid", "tok-1"),
	}
	r1, _ := b.record("moved-guid")
	if verifyListedOwnership(movedRow, b.targetFor("moved-guid", r1, true)) {
		t.Fatal("verifyListedOwnership must remain false when VM storage moved")
	}

	// Verify list request passed notes and notePrefixes for the PS fallback scan.
	reqs := m.requests(t, "list")
	if len(reqs) != 1 {
		t.Fatalf("expected 1 list request, got %d", len(reqs))
	}
	var lr struct {
		Notes        []string `json:"notes"`
		NotePrefixes []string `json:"notePrefixes"`
	}
	if err := json.Unmarshal(reqs[0], &lr); err != nil {
		t.Fatal(err)
	}
	wantNotes := []string{
		ownerNote("moved-guid", "tok-1"),
		ownerNote("moved-noguid", "tok-2"),
		ownerNote("moved-stopped", "tok-3"),
	}
	wantPrefixes := []string{
		"runherd:v1:id=moved-broken:",
		"runherd:v1:id=moved-missing:",
	}
	if !slices.Equal(lr.Notes, wantNotes) {
		t.Fatalf("list notes = %v, want %v", lr.Notes, wantNotes)
	}
	if !slices.Equal(lr.NotePrefixes, wantPrefixes) {
		t.Fatalf("list notePrefixes = %v, want %v", lr.NotePrefixes, wantPrefixes)
	}
}

func TestBrokenRecordRecoversWithoutDestroy(t *testing.T) {
	b, m := testBackend(t)
	writeRecord(t, b, "healthy", record{Address: netip.MustParseAddr("127.77.0.10"), VMID: testGUID1, Owner: "tok-h", LocalDNS: true})
	const id = "transient"
	dir := b.path("vms", id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	valid := record{Address: netip.MustParseAddr("127.77.0.11"), VMID: testGUID2, Owner: "tok-t", Base: "linux-x64@keep.vhdx", LocalDNS: true}
	validBytes, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(dir, "vm.json")
	if err := os.WriteFile(recordPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reopen backend so vm.json failure is recorded in b.broken at startup.
	b = openBackend(t, b.Options, m)
	if b.recordError(id) == nil {
		t.Fatal("expected transient record in b.broken at startup")
	}

	// Configure while broken updates only healthy, does NOT cache enforcedLocal,
	// and returns an error naming the broken record.
	if err := b.Configure(t.Context(), api.Reach{Block: prefixes("130.92.0.0/16")}); err == nil || !strings.Contains(err.Error(), id) {
		t.Fatalf("Configure while broken = %v, want error naming %s", err, id)
	}
	if len(m.requests(t, "protect")) != 1 {
		t.Fatalf("expected 1 protect request while broken, got %d", len(m.requests(t, "protect")))
	}
	b.mu.Lock()
	cached := b.enforcedLocal != nil
	b.mu.Unlock()
	if cached {
		t.Fatal("enforcedLocal must not be cached while a broken record exists")
	}

	// Recover vm.json on disk without calling Destroy.
	if err := os.WriteFile(recordPath, validBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// List must reload the recovered record and clear b.broken.
	m.answer(t, "list", asJSON(t, map[string]any{
		"vms": []listedVM{
			{
				ID: testGUID1, Name: "runherd-healthy", State: 2,
				Path:  b.path("vms", "healthy"),
				Notes: ownerNote("healthy", "tok-h"),
			},
			{
				ID: testGUID2, Name: "runherd-transient", State: 2,
				Path:  b.path("vms", id),
				Notes: ownerNote(id, "tok-t"),
			},
		},
	}))
	states, err := b.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := []vm.State{
		{ID: "healthy", Running: true},
		{ID: id, Running: true},
	}
	if !slices.Equal(states, want) {
		t.Fatalf("List after recovery = %+v, want %+v", states, want)
	}
	if b.recordError(id) != nil {
		t.Fatal("expected b.broken cleared after List reloaded valid vm.json")
	}
	if got, ok := b.record(id); !ok || got != valid {
		t.Fatalf("recovered record = %+v (ok=%v), want %+v", got, ok, valid)
	}

	// Next Configure with the SAME reach must re-enforce policy because enforcedLocal was invalidated.
	if err := b.Configure(t.Context(), api.Reach{Block: prefixes("130.92.0.0/16")}); err != nil {
		t.Fatalf("Configure after recovery failed: %v", err)
	}
	protectReqs := m.requests(t, "protect")
	if len(protectReqs) != 3 {
		t.Fatalf("expected protect re-run for healthy + recovered VM (total 3), got %d", len(protectReqs))
	}
	sawRecovered := false
	for _, raw := range protectReqs[1:] {
		var pr protectRequest
		if err := json.Unmarshal(raw, &pr); err != nil {
			t.Fatal(err)
		}
		if pr.Name == "runherd-"+id && pr.ID == testGUID2 {
			sawRecovered = true
		}
	}
	if !sawRecovered {
		t.Fatal("Configure after recovery did not apply policy to recovered VM")
	}

	// Yield must also include the recovered VM.
	if err := b.Yield(t.Context(), true); err != nil {
		t.Fatalf("Yield after recovery failed: %v", err)
	}
	var yr struct {
		Targets []vmTarget `json:"targets"`
	}
	if err := json.Unmarshal(m.requests(t, "yield")[0], &yr); err != nil {
		t.Fatal(err)
	}
	if len(yr.Targets) != 2 {
		t.Fatalf("expected 2 yield targets after recovery, got %+v", yr.Targets)
	}

	// Destroy must never have been called.
	if len(m.requests(t, "destroy")) != 0 {
		t.Fatalf("destroy was unexpectedly called during recovery")
	}
}

func TestBrokenRecordStaysBrokenIfDeletedDuringReload(t *testing.T) {
	b, m := testBackend(t)
	const id = "vanished"
	dir := b.path("vms", id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(dir, "vm.json")
	if err := os.WriteFile(recordPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	b = openBackend(t, b.Options, m)
	if b.recordError(id) == nil {
		t.Fatal("expected record in b.broken")
	}
	if err := os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	m.answer(t, "list", `{"vms":[]}`)
	if _, err := b.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.recordError(id) == nil {
		t.Fatal("broken record must remain protected when vm.json disappears")
	}
}
