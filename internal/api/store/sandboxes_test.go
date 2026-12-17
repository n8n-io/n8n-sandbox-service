package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

func TestSandboxFilterWhere(t *testing.T) {
	pg := func(position int) string { return fmt.Sprintf("$%d", position) }
	for _, tc := range []struct {
		filter   SandboxFilter
		wantCond string
		wantArgs []any
	}{
		{KindFilter(sandboxkind.Code), "id = $1 AND kind IN ($2)", []any{"id", "code"}},
		{KindFilter(sandboxkind.General, sandboxkind.General), "id = $1 AND kind IN ($2, $3)", []any{"id", "general", "general"}},
		{KindFilter(sandboxkind.All()...), "id = $1", []any{"id"}},
		{KindFilter(sandboxkind.Code, sandboxkind.General), "id = $1", []any{"id"}},
		{SandboxFilter{Kinds: sandboxkind.All(), TenantID: "t"}, "id = $1 AND tenant_id = $2", []any{"id", "t"}},
		{SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: "t"}, "id = $1 AND kind IN ($2) AND tenant_id = $3", []any{"id", "code", "t"}},
		{SandboxFilter{Kinds: sandboxkind.All(), Draining: true}, "id = $1 AND sandboxes.draining_since <> 0", []any{"id"}},
		{SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: "t", Draining: true}, "id = $1 AND kind IN ($2) AND tenant_id = $3 AND sandboxes.draining_since <> 0", []any{"id", "code", "t"}},
	} {
		cond, args, err := tc.filter.where([]string{"id = $1"}, []any{"id"}, pg)
		if err != nil || cond != tc.wantCond || !slices.Equal(args, tc.wantArgs) {
			t.Errorf("where(%+v) = %q %v err=%v, want %q %v", tc.filter, cond, args, err, tc.wantCond, tc.wantArgs)
		}
	}
	// No condition at all is "", so callers leave out WHERE and SQLite counts
	// without a scan.
	if cond, args, err := KindFilter(sandboxkind.All()...).where(nil, nil, pg); err != nil || cond != "" || len(args) != 0 {
		t.Errorf("where(all kinds) = %q %v err=%v, want no condition", cond, args, err)
	}
	for _, filter := range []SandboxFilter{{}, KindFilter(sandboxkind.General, "x"), KindFilter(sandboxkind.General, sandboxkind.Code, "")} {
		if _, _, err := filter.where(nil, nil, pg); err == nil {
			t.Errorf("where(%+v): got nil error", filter)
		}
	}
}

func TestKindScoping(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testKindScoping(t, sqlite, "18181818-1818-1818-1818-181818181818", "19191919-1919-1919-1919-191919191919")
}

// testKindScoping runs against both backends; tenantA and tenantB must not
// exist yet. Each getter and filter sees only the kinds and tenants it names.
func testKindScoping(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	// Each tenant has a sandbox of each kind: tenantA's are running, tenantB's
	// stopped.
	var genA, codeA, genB, codeB string
	for _, tc := range []struct {
		tenantID, status string
		gen, code        *string
	}{
		{tenantA, "running", &genA, &codeA},
		{tenantB, "stopped", &genB, &codeB},
	} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: tc.tenantID, Name: "t", CreatedAt: 1}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(tc.tenantID) })
		*tc.gen, *tc.code = "general-"+tc.tenantID, "code-"+tc.tenantID
		for _, rec := range []*SandboxRecord{
			{ID: *tc.gen, Kind: sandboxkind.General},
			{ID: *tc.code, Kind: sandboxkind.Code, Name: "n"},
		} {
			rec.Status, rec.CreatedAt, rec.LastActiveAt, rec.TenantID = tc.status, 1, 100, tc.tenantID
			if err := sandboxStore.Create(rec); err != nil {
				t.Fatalf("create %s: %v", rec.ID, err)
			}
			t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		}
	}

	// The Postgres database is shared with other tests, so only the rows of
	// the two tenants count.
	ids := func(recs []*SandboxRecord) []string {
		var out []string
		for _, record := range recs {
			if record.TenantID == tenantA || record.TenantID == tenantB {
				out = append(out, record.ID)
			}
		}
		slices.Sort(out)
		return out
	}
	wantIDs := func(what string, recs []*SandboxRecord, err error, want ...string) {
		t.Helper()
		slices.Sort(want)
		if err != nil || !slices.Equal(ids(recs), want) {
			t.Fatalf("%s: %v err=%v, want %v", what, ids(recs), err, want)
		}
	}
	ofTenant := func(tenantID string, kinds ...sandboxkind.Kind) SandboxFilter {
		return SandboxFilter{Kinds: kinds, TenantID: tenantID}
	}
	wantCount := func(what string, filter SandboxFilter, want int64) {
		t.Helper()
		if count, err := sandboxStore.Count(filter); err != nil || count != want {
			t.Fatalf("%s = %d err=%v, want %d", what, count, err, want)
		}
	}

	// GetAnyKind finds a sandbox of any kind; the other getters only their own.
	for _, tc := range []struct {
		name string
		get  func(string) (*SandboxRecord, error)
		id   string
		want bool
	}{
		{"GetAnyKind(genA)", sandboxStore.GetAnyKind, genA, true},
		{"GetAnyKind(codeA)", sandboxStore.GetAnyKind, codeA, true},
		{"GetGeneralSandbox(genA)", sandboxStore.GetGeneralSandbox, genA, true},
		{"GetGeneralSandbox(codeA)", sandboxStore.GetGeneralSandbox, codeA, false},
		{"GetCodeSandbox(codeA)", sandboxStore.GetCodeSandbox, codeA, true},
		{"GetCodeSandbox(genA)", sandboxStore.GetCodeSandbox, genA, false},
	} {
		got, err := tc.get(tc.id)
		if err != nil || (got != nil) != tc.want || (got != nil && got.ID != tc.id) {
			t.Fatalf("%s: %+v err=%v, want found=%v", tc.name, got, err, tc.want)
		}
	}

	recs, err := sandboxStore.List(KindFilter(sandboxkind.General))
	wantIDs("List(general)", recs, err, genA, genB)
	recs, err = sandboxStore.List(KindFilter(sandboxkind.All()...))
	wantIDs("List(all)", recs, err, genA, codeA, genB, codeB)
	recs, err = sandboxStore.List(ofTenant(tenantA, sandboxkind.Code))
	wantIDs("List(tenantA, code)", recs, err, codeA)
	recs, err = sandboxStore.List(ofTenant(tenantB, sandboxkind.All()...))
	wantIDs("List(tenantB, all)", recs, err, genB, codeB)
	wantCount("Count(tenantA, general)", ofTenant(tenantA, sandboxkind.General), 1)
	wantCount("Count(tenantA, all)", ofTenant(tenantA, sandboxkind.All()...), 2)
	wantCount("Count(tenantB, code)", ofTenant(tenantB, sandboxkind.Code), 1)

	// Running code sandboxes have their own idle pass.
	recs, err = sandboxStore.ListForIdleReapStop(200, false)
	wantIDs("ListForIdleReapStop", recs, err, genA)
	recs, err = sandboxStore.ListForIdleCodeDelete(200, 30)
	wantIDs("ListForIdleCodeDelete", recs, err, codeA)
	recs, err = sandboxStore.ListForIdleReapDelete(200)
	wantIDs("ListForIdleReapDelete", recs, err, genB, codeB)

	// Kinds are checked, and no kinds is an error rather than every kind.
	if _, err := sandboxStore.List(KindFilter("")); err == nil {
		t.Fatal("List with an empty kind: got nil error")
	}
	if _, err := sandboxStore.List(SandboxFilter{}); err == nil {
		t.Fatal("List without kinds: got nil error")
	}
	if _, err := sandboxStore.Count(KindFilter("Code")); err == nil {
		t.Fatal("Count with an unknown kind: got nil error")
	}
}

func TestStorePersistsDockerMetadata(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()

	rec := &SandboxRecord{
		ID:           "sandbox-1",
		Status:       "running",
		CreatedAt:    1,
		LastActiveAt: 2,
		ContainerIP:  "172.30.0.2",
		DaemonPort:   8081,
		Ephemeral:    true,
		Egress:       "none",
		Kind:         sandboxkind.General,
		Volumes:      `[{"name":"a","mount_path":"/mnt/a"}]`,
	}
	if err := sqlite.Create(rec); err != nil {
		t.Fatalf("create record: %v", err)
	}

	got, err := sqlite.GetAnyKind(rec.ID)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if got == nil {
		t.Fatal("expected record")
	}
	if got.ContainerIP != rec.ContainerIP || got.DaemonPort != rec.DaemonPort || !got.Ephemeral || got.Egress != "none" || got.Volumes != rec.Volumes {
		t.Fatalf("unexpected docker metadata: %+v", got)
	}
	if err := sqlite.Create(&SandboxRecord{ID: "sandbox-bad-json", Status: "running", Kind: sandboxkind.General, Volumes: "not json"}); err == nil {
		t.Fatal("Create() accepted invalid JSON in Volumes")
	}
}

// Rows from before the egress column existed read back as public.
func TestEgressMigrationBackfillsPublic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.db")
	sqlite, err := New(path)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	// Roll the schema back to before the column and plant a row there.
	if _, err := sqlite.db.Exec(`ALTER TABLE sandboxes DROP COLUMN egress`); err != nil {
		t.Fatalf("drop egress column: %v", err)
	}
	if _, err := sqlite.db.Exec(`INSERT INTO sandboxes (id, status, created_at, last_active_at, rootfs_path, socket_path, container_ip)
		VALUES ('legacy', 'running', 1, 2, '', '', '')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := sqlite.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	sqlite, err = New(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer sqlite.Close()
	got, err := sqlite.GetAnyKind("legacy")
	if err != nil || got == nil {
		t.Fatalf("get legacy row: got=%v err=%v", got, err)
	}
	if got.Egress != "public" {
		t.Fatalf("legacy egress = %q, want public", got.Egress)
	}
}

// Rows from before the code sandbox columns existed read back as general-kind
// sandboxes without a name, a group or lifetime settings.
func TestCodeSandboxColumnsMigrationBackfillsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api.db")
	sqlite, err := New(path)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	// Roll the schema back to before the columns and plant a row there.
	if _, err := sqlite.db.Exec(`DROP INDEX ` + codeNameIndex); err != nil {
		t.Fatalf("drop code name index: %v", err)
	}
	if _, err := sqlite.db.Exec(`DROP INDEX sandboxes_group_idx`); err != nil {
		t.Fatalf("drop group index: %v", err)
	}
	if _, err := sqlite.db.Exec(`DROP INDEX sandboxes_drain_deadline_idx`); err != nil {
		t.Fatalf("drop drain deadline index: %v", err)
	}
	for _, col := range []string{"kind", "name", "group_key", "options_hash", "idle_timeout_ms", "max_age_ms", "draining_since", "drain_deadline"} {
		if _, err := sqlite.db.Exec(`ALTER TABLE sandboxes DROP COLUMN ` + col); err != nil {
			t.Fatalf("drop %s column: %v", col, err)
		}
	}
	if _, err := sqlite.db.Exec(`INSERT INTO sandboxes (id, status, created_at, last_active_at, rootfs_path, socket_path, container_ip)
		VALUES ('legacy', 'running', 1, 2, '', '', '')`); err != nil {
		t.Fatalf("insert legacy row: %v", err)
	}
	if err := sqlite.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	sqlite, err = New(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	got, err := sqlite.GetAnyKind("legacy")
	if err != nil || got == nil {
		t.Fatalf("get legacy row: got=%v err=%v", got, err)
	}
	if got.Kind != sandboxkind.General || got.Name != "" || got.Group != "" || got.OptionsHash != "" ||
		got.IdleTimeoutMs != 0 || got.MaxAgeMs != 0 || got.DrainingSince != 0 || got.DrainDeadline != 0 {
		t.Fatalf("legacy row: %+v, want general kind and zero code sandbox fields", got)
	}
	// The migration also brings back the name index and the column checks.
	testCodeSandboxNames(t, sqlite, "16161616-1616-1616-1616-161616161616", "17171717-1717-1717-1717-171717171717")
}

func TestCodeSandboxNames(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testCodeSandboxNames(t, sqlite, "14141414-1414-1414-1414-141414141414", "15151515-1515-1515-1515-151515151515")
}

// testCodeSandboxNames runs against both backends; the tenants must not exist yet.
func testCodeSandboxNames(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	now := time.Now().Unix()
	for _, id := range []string{tenantA, tenantB} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: id, Name: "t", CreatedAt: now}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(id) })
	}

	created := 0
	create := func(rec SandboxRecord) (*SandboxRecord, error) {
		created++
		rec.ID = fmt.Sprintf("code-%d-%s", created, tenantA)
		rec.Status, rec.CreatedAt, rec.LastActiveAt = "running", now, now
		err := sandboxStore.Create(&rec)
		if err == nil {
			t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		}
		return &rec, err
	}
	code := func(tenantID, name string) SandboxRecord {
		return SandboxRecord{TenantID: tenantID, Kind: sandboxkind.Code, Name: name, OptionsHash: "h"}
	}

	// Every field round-trips.
	first, err := create(SandboxRecord{
		TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", Group: "g1", OptionsHash: "hash-1",
		IdleTimeoutMs: 30000, MaxAgeMs: 60000, Egress: "none",
	})
	if err != nil {
		t.Fatalf("create code sandbox: %v", err)
	}
	got, err := sandboxStore.GetAnyKind(first.ID)
	if err != nil || got == nil || *got != *first {
		t.Fatalf("Get: %+v err=%v, want %+v", got, err, first)
	}
	got, err = sandboxStore.GetCodeSandboxByName(tenantA, "n1")
	if err != nil || got == nil || got.ID != first.ID {
		t.Fatalf("GetCodeSandboxByName: %+v err=%v, want %s", got, err, first.ID)
	}

	// The kind is required.
	if _, err := create(SandboxRecord{TenantID: tenantA}); err == nil {
		t.Fatal("create without a kind: got nil error")
	}

	if _, err := create(code(tenantA, "n1")); !errors.Is(err, ErrSandboxNameTaken) {
		t.Fatalf("same name, same tenant: got %v, want ErrSandboxNameTaken", err)
	}
	if _, err := create(code(tenantB, "n1")); err != nil {
		t.Fatalf("same name, other tenant: %v", err)
	}
	// General sandboxes do not take code sandbox names.
	if _, err := create(SandboxRecord{Kind: sandboxkind.General, TenantID: tenantA, Name: "n2"}); err != nil {
		t.Fatalf("general kind with a name: %v", err)
	}
	if _, err := create(SandboxRecord{Kind: sandboxkind.General, TenantID: tenantA, Name: "n2"}); err != nil {
		t.Fatalf("second general kind with the same name: %v", err)
	}
	if got, err := sandboxStore.GetCodeSandboxByName(tenantA, "n2"); err != nil || got != nil {
		t.Fatalf("GetCodeSandboxByName(general kind): %+v err=%v, want nil", got, err)
	}
	if got, err := sandboxStore.GetCodeSandboxByName(tenantA, "missing"); err != nil || got != nil {
		t.Fatalf("GetCodeSandboxByName(missing): %+v err=%v, want nil", got, err)
	}

	// A draining sandbox frees its name, and the lookup skips it.
	draining := code(tenantA, "n3")
	draining.DrainingSince, draining.DrainDeadline = now, now+60
	drained, err := create(draining)
	if err != nil {
		t.Fatalf("create draining code sandbox: %v", err)
	}
	if got, err := sandboxStore.GetAnyKind(drained.ID); err != nil || got == nil || *got != *drained {
		t.Fatalf("Get(draining): %+v err=%v, want %+v", got, err, drained)
	}
	if got, err := sandboxStore.GetCodeSandboxByName(tenantA, "n3"); err != nil || got != nil {
		t.Fatalf("GetCodeSandboxByName(draining only): %+v err=%v, want nil", got, err)
	}
	current, err := create(code(tenantA, "n3"))
	if err != nil {
		t.Fatalf("create next to a draining sandbox: %v", err)
	}
	got, err = sandboxStore.GetCodeSandboxByName(tenantA, "n3")
	if err != nil || got == nil || got.ID != current.ID {
		t.Fatalf("GetCodeSandboxByName(n3): %+v err=%v, want %s, not draining %s", got, err, current.ID, drained.ID)
	}

	// The list holds draining sandboxes too, but no general sandboxes and none
	// of other tenants.
	listIDs := func(tenantID, name string) map[string]bool {
		t.Helper()
		recs, err := sandboxStore.ListCodeSandboxesByName(tenantID, name)
		if err != nil {
			t.Fatalf("ListCodeSandboxesByName(%s): %v", name, err)
		}
		ids := map[string]bool{}
		for _, rec := range recs {
			ids[rec.ID] = true
		}
		return ids
	}
	if ids := listIDs(tenantA, "n3"); len(ids) != 2 || !ids[drained.ID] || !ids[current.ID] {
		t.Fatalf("ListCodeSandboxesByName(n3) = %v, want %s and %s", ids, drained.ID, current.ID)
	}
	if ids := listIDs(tenantA, "n1"); len(ids) != 1 || !ids[first.ID] {
		t.Fatalf("ListCodeSandboxesByName(n1) = %v, want only %s", ids, first.ID)
	}
	if ids := listIDs(tenantA, "n2"); len(ids) != 0 {
		t.Fatalf("ListCodeSandboxesByName(general kind) = %v, want none", ids)
	}
	if ids := listIDs(tenantB, "n3"); len(ids) != 0 {
		t.Fatalf("ListCodeSandboxesByName(other tenant) = %v, want none", ids)
	}

	// The list is oldest first. The ids sort the other way, so an order by id
	// fails too.
	older := code(tenantA, "n5")
	older.ID, older.Status, older.CreatedAt, older.LastActiveAt = "code-b-"+tenantA, "running", now-10, now-10
	older.DrainingSince = now
	newer := code(tenantA, "n5")
	newer.ID, newer.Status, newer.CreatedAt, newer.LastActiveAt = "code-a-"+tenantA, "running", now, now
	for _, rec := range []*SandboxRecord{&older, &newer} {
		if err := sandboxStore.Create(rec); err != nil {
			t.Fatalf("create %s: %v", rec.ID, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
	}
	recs, err := sandboxStore.ListCodeSandboxesByName(tenantA, "n5")
	if err != nil || len(recs) != 2 || recs[0].ID != older.ID || recs[1].ID != newer.ID {
		t.Fatalf("ListCodeSandboxesByName(n5) = %v err=%v, want [%s %s]", recs, err, older.ID, newer.ID)
	}

	// A duplicate id is not a name conflict.
	dup := code(tenantA, "n4")
	dup.ID, dup.Status, dup.CreatedAt, dup.LastActiveAt = first.ID, "running", now, now
	if err := sandboxStore.Create(&dup); err == nil || errors.Is(err, ErrSandboxNameTaken) {
		t.Fatalf("duplicate id: got %v, want a non-name error", err)
	}

	// Both backends hold the same limits on kind and on lengths.
	for _, tc := range []struct {
		name string
		rec  SandboxRecord
		ok   bool
	}{
		{name: "unknown kind", rec: SandboxRecord{TenantID: tenantA, Kind: "Code", Name: "k1"}},
		{name: "name at limit", rec: code(tenantA, strings.Repeat("n", 128)), ok: true},
		{name: "name too long", rec: code(tenantA, strings.Repeat("m", 129))},
		{name: "group at limit", rec: SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "g1", Group: strings.Repeat("g", 128)}, ok: true},
		{name: "group too long", rec: SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "g2", Group: strings.Repeat("g", 129)}},
		{name: "options hash at limit", rec: SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "h1", OptionsHash: strings.Repeat("h", 512)}, ok: true},
		{name: "options hash too long", rec: SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "h2", OptionsHash: strings.Repeat("h", 513)}},
	} {
		_, err := create(tc.rec)
		if tc.ok && err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !tc.ok && (err == nil || errors.Is(err, ErrSandboxNameTaken)) {
			t.Fatalf("%s: got %v, want a constraint error", tc.name, err)
		}
	}

	// Deleting the sandbox frees its name.
	if err := sandboxStore.Delete(first.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := create(code(tenantA, "n1")); err != nil {
		t.Fatalf("create after delete: %v", err)
	}
}

func TestCodeSandboxCounts(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	testCodeSandboxCounts(t, sqlite)
}

func testCodeSandboxCounts(t *testing.T, sandboxStore SandboxStore) {
	t.Helper()
	wantByGroup, err := sandboxStore.CodeSandboxCounts()
	if err != nil {
		t.Fatal(err)
	}
	for index, sample := range []struct {
		group     string
		scopeType string
		state     string
	}{
		{"e:one", "execution", "ready"},
		{"e:two", "execution", "ready"},
		{"e:one", "execution", "draining"},
		{"w:one", "workflow", "ready"},
		{"p:two", "project", "draining"},
		{"r:", "single_use", "ready"},
		{"", "unknown", "ready"},
		{"E:one", "unknown", "ready"},
		{"w", "unknown", "ready"},
		{"project:one", "unknown", "draining"},
	} {
		if got := CodeScopeType(sample.group); got != sample.scopeType {
			t.Errorf("CodeScopeType(%q) = %q, want %q", sample.group, got, sample.scopeType)
		}
		id := fmt.Sprintf("code-count-%d", index)
		record := SandboxRecord{ID: id, TenantID: AdminTenantID, Kind: sandboxkind.Code, Name: id, Group: sample.group, OptionsHash: "h"}
		if sample.state == "draining" {
			record.DrainingSince, record.DrainDeadline = 1, 2
		}
		if err := sandboxStore.Create(&record); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(id) })
		wantByGroup[CodeSandboxGroup{ScopeType: sample.scopeType, State: sample.state}]++
	}
	general := SandboxRecord{ID: "code-count-general", TenantID: AdminTenantID, Kind: sandboxkind.General, Group: "e:one"}
	if err := sandboxStore.Create(&general); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sandboxStore.Delete(general.ID) })
	got, err := sandboxStore.CodeSandboxCounts()
	if err != nil || !maps.Equal(got, wantByGroup) {
		t.Fatalf("CodeSandboxCounts() = %v err=%v, want %v", got, err, wantByGroup)
	}
}

func TestListCodeSandboxesByGroup(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testListCodeSandboxesByGroup(t, sqlite, "22222222-2020-2020-2020-202020202020", "23232323-2121-2121-2121-212121212121")
}

// testListCodeSandboxesByGroup runs on both backends. The tenants must not
// exist before it runs.
func testListCodeSandboxesByGroup(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	now := time.Now().Unix()
	for _, id := range []string{tenantA, tenantB} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: id, Name: "t", CreatedAt: now}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(id) })
	}
	create := func(id string, createdAt int64, rec SandboxRecord) string {
		t.Helper()
		rec.ID = id + "-" + tenantA
		rec.Status, rec.CreatedAt, rec.LastActiveAt, rec.OptionsHash = "running", createdAt, createdAt, "h"
		if err := sandboxStore.Create(&rec); err != nil {
			t.Fatalf("create %s: %v", rec.ID, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		return rec.ID
	}
	// The ids sort the other way, so an order by id fails.
	older := create("group-b", now-10, SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", Group: "g1", DrainingSince: now, DrainDeadline: now + 60})
	newer := create("group-a", now, SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", Group: "g1"})
	create("group-c", now, SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n2", Group: "g2"})
	create("group-d", now, SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n3"})
	create("group-e", now, SandboxRecord{TenantID: tenantA, Kind: sandboxkind.General, Group: "g1"})
	create("group-f", now, SandboxRecord{TenantID: tenantB, Kind: sandboxkind.Code, Name: "n1", Group: "g1"})

	// The list holds the draining sandboxes too, oldest first, but no general
	// sandbox, no sandbox of another group and none of another tenant.
	recs, err := sandboxStore.ListCodeSandboxesByGroup(tenantA, "g1")
	if err != nil || len(recs) != 2 || recs[0].ID != older || recs[1].ID != newer {
		t.Fatalf("ListCodeSandboxesByGroup(g1) = %v err=%v, want [%s %s]", recs, err, older, newer)
	}
	// The empty group selects no sandbox, also not the one with no group.
	for _, group := range []string{"", "missing"} {
		if recs, err := sandboxStore.ListCodeSandboxesByGroup(tenantA, group); err != nil || len(recs) != 0 {
			t.Fatalf("ListCodeSandboxesByGroup(%q) = %v err=%v, want none", group, recs, err)
		}
	}
}

func TestSetCodeSandboxGroupsDraining(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testSetCodeSandboxGroupsDraining(t, sqlite, "20202020-2020-2020-2020-202020202020", "21212121-2121-2121-2121-212121212121")
}

// testSetCodeSandboxGroupsDraining runs on both backends. The tenants must
// not exist before it runs.
func testSetCodeSandboxGroupsDraining(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	now := time.Now().Unix()
	for _, id := range []string{tenantA, tenantB} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: id, Name: "t", CreatedAt: now}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(id) })
	}

	created := 0
	create := func(rec SandboxRecord) string {
		t.Helper()
		created++
		rec.ID = fmt.Sprintf("drain-%d-%s", created, tenantA)
		rec.Status, rec.CreatedAt, rec.LastActiveAt, rec.OptionsHash = "running", now, now, "h"
		if err := sandboxStore.Create(&rec); err != nil {
			t.Fatalf("create %s: %v", rec.Name, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		return rec.ID
	}
	firstOfGroup1 := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", Group: "g1"})
	ofGroup2 := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n2", Group: "g2"})
	ofGroup3 := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n3", Group: "g3"})
	withoutGroup := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n4"})
	// Each sandbox gets this time between its draining_since and its
	// drain_deadline.
	const gracePeriod = 90
	drainedBefore := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n5", Group: "g1", DrainingSince: now - 100, DrainDeadline: now - 100 + gracePeriod})
	general := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.General, Group: "g1"})
	ofOtherTenant := create(SandboxRecord{TenantID: tenantB, Kind: sandboxkind.Code, Name: "n1", Group: "g1"})

	// setDraining returns the sorted ids of the sandboxes the call made
	// draining, after a check of the records it returned.
	setDraining := func(groups []string, drainingSince int64) []string {
		t.Helper()
		recs, err := sandboxStore.SetCodeSandboxGroupsDraining(context.Background(), tenantA, groups, drainingSince, drainingSince+gracePeriod)
		if err != nil {
			t.Fatalf("SetCodeSandboxGroupsDraining(%v): %v", groups, err)
		}
		ids := make([]string, 0, len(recs))
		for _, rec := range recs {
			stored, err := sandboxStore.GetAnyKind(rec.ID)
			if err != nil || stored == nil || *stored != *rec || rec.DrainingSince != drainingSince || rec.DrainDeadline != drainingSince+gracePeriod {
				t.Fatalf("returned %+v, stored %+v err=%v, want both draining since %d until %d", rec, stored, err, drainingSince, drainingSince+gracePeriod)
			}
			ids = append(ids, rec.ID)
		}
		slices.Sort(ids)
		return ids
	}
	// wantDrainingSince checks draining_since, and that drain_deadline is the
	// grace period after it, or 0 for a sandbox that is not draining.
	wantDrainingSince := func(drainingSinceByID map[string]int64) {
		t.Helper()
		for id, want := range drainingSinceByID {
			wantDeadline := int64(0)
			if want != 0 {
				wantDeadline = want + gracePeriod
			}
			rec, err := sandboxStore.GetAnyKind(id)
			if err != nil || rec == nil || rec.DrainingSince != want || rec.DrainDeadline != wantDeadline {
				t.Fatalf("%s: %+v err=%v, want draining_since %d and drain_deadline %d", id, rec, err, want, wantDeadline)
			}
		}
	}

	// Only the code sandboxes of the tenant that have one of the groups and
	// are not draining change. The empty group selects no sandbox.
	if got, want := setDraining([]string{"g1", "g2", "", "missing"}, now), []string{firstOfGroup1, ofGroup2}; !slices.Equal(got, want) {
		t.Fatalf("made draining %v, want %v", got, want)
	}
	wantDrainingSince(map[string]int64{
		firstOfGroup1: now, ofGroup2: now, ofGroup3: 0, withoutGroup: 0,
		drainedBefore: now - 100, general: 0, ofOtherTenant: 0,
	})

	// The filter of draining sandboxes selects them and no other sandbox, in
	// List and in Count.
	drainingOfTenantA := SandboxFilter{Kinds: []sandboxkind.Kind{sandboxkind.Code}, TenantID: tenantA, Draining: true}
	listed, err := sandboxStore.List(drainingOfTenantA)
	if err != nil {
		t.Fatalf("list draining sandboxes: %v", err)
	}
	listedIDs := make([]string, len(listed))
	for index, rec := range listed {
		listedIDs[index] = rec.ID
	}
	slices.Sort(listedIDs)
	if want := []string{firstOfGroup1, ofGroup2, drainedBefore}; !slices.Equal(listedIDs, want) {
		t.Fatalf("listed draining sandboxes %v, want %v", listedIDs, want)
	}
	if count, err := sandboxStore.Count(drainingOfTenantA); err != nil || count != 3 {
		t.Fatalf("count of draining sandboxes = %d err=%v, want 3", count, err)
	}

	// A repeat changes nothing. Each sandbox keeps its first time and its
	// first deadline.
	if got := setDraining([]string{"g1", "g2"}, now+50); len(got) != 0 {
		t.Fatalf("repeat made draining %v, want none", got)
	}
	wantDrainingSince(map[string]int64{firstOfGroup1: now, ofGroup2: now, drainedBefore: now - 100})

	// The name is free at once, and a later call selects only its new sandbox.
	secondOfGroup1 := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", Group: "g1"})
	if got, want := setDraining([]string{"g1"}, now+60), []string{secondOfGroup1}; !slices.Equal(got, want) {
		t.Fatalf("made draining %v, want %v", got, want)
	}
	wantDrainingSince(map[string]int64{firstOfGroup1: now, secondOfGroup1: now + 60})

	for _, noGroups := range [][]string{nil, {}} {
		if got := setDraining(noGroups, now); len(got) != 0 {
			t.Fatalf("groups %#v made draining %v, want none", noGroups, got)
		}
	}

	// A time of 0 or less is an error and changes nothing.
	for _, notATime := range []int64{0, -1} {
		recs, err := sandboxStore.SetCodeSandboxGroupsDraining(context.Background(), tenantA, []string{"g3"}, notATime, now)
		if !errors.Is(err, errInvalidDrainingSince) || recs != nil {
			t.Fatalf("draining since %d: returned %v err=%v, want errInvalidDrainingSince", notATime, recs, err)
		}
	}
	// So is a deadline before the time.
	if recs, err := sandboxStore.SetCodeSandboxGroupsDraining(context.Background(), tenantA, []string{"g3"}, now, now-1); !errors.Is(err, errInvalidDrainDeadline) || recs != nil {
		t.Fatalf("deadline before the time: returned %v err=%v, want errInvalidDrainDeadline", recs, err)
	}
	wantDrainingSince(map[string]int64{ofGroup3: 0})

	// A call whose context has ended fails and changes nothing.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sandboxStore.SetCodeSandboxGroupsDraining(ended, tenantA, []string{"g3"}, now, now+gracePeriod); !errors.Is(err, context.Canceled) {
		t.Fatalf("call with an ended context: got %v, want context.Canceled", err)
	}
	wantDrainingSince(map[string]int64{ofGroup3: 0, withoutGroup: 0, ofOtherTenant: 0})
}

func TestSetCodeSandboxDraining(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testSetCodeSandboxDraining(t, sqlite, "22222222-2020-2020-2020-202020202020", "23232323-2121-2121-2121-212121212121")
}

// testSetCodeSandboxDraining runs on both backends. The tenants must not
// exist before it runs.
func testSetCodeSandboxDraining(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	now := time.Now().Unix()
	for _, id := range []string{tenantA, tenantB} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: id, Name: "t", CreatedAt: now}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(id) })
	}

	created := 0
	create := func(rec SandboxRecord) string {
		t.Helper()
		created++
		rec.ID = fmt.Sprintf("drain-one-%d-%s", created, tenantA)
		rec.Status, rec.CreatedAt, rec.LastActiveAt, rec.OptionsHash = "running", now, now, "h"
		if err := sandboxStore.Create(&rec); err != nil {
			t.Fatalf("create %s: %v", rec.Name, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		return rec.ID
	}
	// Each sandbox gets this time between its draining_since and its
	// drain_deadline.
	const gracePeriod = 90
	notDraining := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1"})
	other := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n2"})
	drainedBefore := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n3", DrainingSince: now - 100, DrainDeadline: now - 100 + gracePeriod})
	general := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.General})
	ofOtherTenant := create(SandboxRecord{TenantID: tenantB, Kind: sandboxkind.Code, Name: "n1"})

	// setDraining reports whether the call made the sandbox draining, after
	// a check of the record it returned.
	setDraining := func(id string, drainingSince int64) bool {
		t.Helper()
		recs, err := sandboxStore.SetCodeSandboxDraining(context.Background(), id, drainingSince, drainingSince+gracePeriod)
		if err != nil || len(recs) > 1 {
			t.Fatalf("SetCodeSandboxDraining(%s) = %v err=%v, want one sandbox at most", id, recs, err)
		}
		if len(recs) == 0 {
			return false
		}
		rec := recs[0]
		stored, err := sandboxStore.GetAnyKind(id)
		if err != nil || stored == nil || *stored != *rec || rec.DrainingSince != drainingSince || rec.DrainDeadline != drainingSince+gracePeriod {
			t.Fatalf("returned %+v, stored %+v err=%v, want both draining since %d until %d", rec, stored, err, drainingSince, drainingSince+gracePeriod)
		}
		return true
	}
	// wantDrainingSince checks draining_since, and that drain_deadline is the
	// grace period after it, or 0 for a sandbox that is not draining.
	wantDrainingSince := func(drainingSinceByID map[string]int64) {
		t.Helper()
		for id, want := range drainingSinceByID {
			wantDeadline := int64(0)
			if want != 0 {
				wantDeadline = want + gracePeriod
			}
			rec, err := sandboxStore.GetAnyKind(id)
			if err != nil || rec == nil || rec.DrainingSince != want || rec.DrainDeadline != wantDeadline {
				t.Fatalf("%s: %+v err=%v, want draining_since %d and drain_deadline %d", id, rec, err, want, wantDeadline)
			}
		}
	}

	// Only the sandbox of the id changes.
	if !setDraining(notDraining, now) {
		t.Fatal("made no sandbox draining, want the sandbox of the id")
	}
	wantDrainingSince(map[string]int64{notDraining: now, other: 0, drainedBefore: now - 100, general: 0, ofOtherTenant: 0})

	// A repeat changes nothing. The sandbox keeps its first time and its
	// first deadline.
	for _, alreadyDraining := range []string{notDraining, drainedBefore} {
		if setDraining(alreadyDraining, now+50) {
			t.Fatalf("made %s draining again, want no change", alreadyDraining)
		}
	}
	wantDrainingSince(map[string]int64{notDraining: now, drainedBefore: now - 100})

	// A general sandbox and an unknown id are no code sandbox.
	for _, noCodeSandbox := range []string{general, "missing-" + tenantA} {
		if setDraining(noCodeSandbox, now) {
			t.Fatalf("made %s draining, want no change", noCodeSandbox)
		}
	}
	wantDrainingSince(map[string]int64{general: 0})

	// The call checks no tenant.
	if !setDraining(ofOtherTenant, now+60) {
		t.Fatal("made no sandbox draining, want the sandbox of the other tenant")
	}
	wantDrainingSince(map[string]int64{ofOtherTenant: now + 60})

	// A time of 0 or less is an error and changes nothing.
	for _, notATime := range []int64{0, -1} {
		recs, err := sandboxStore.SetCodeSandboxDraining(context.Background(), other, notATime, now)
		if !errors.Is(err, errInvalidDrainingSince) || recs != nil {
			t.Fatalf("draining since %d: returned %v err=%v, want errInvalidDrainingSince", notATime, recs, err)
		}
	}
	// So is a deadline before the time.
	if recs, err := sandboxStore.SetCodeSandboxDraining(context.Background(), other, now, now-1); !errors.Is(err, errInvalidDrainDeadline) || recs != nil {
		t.Fatalf("deadline before the time: returned %v err=%v, want errInvalidDrainDeadline", recs, err)
	}

	// A call whose context has ended fails and changes nothing.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sandboxStore.SetCodeSandboxDraining(ended, other, now, now+gracePeriod); !errors.Is(err, context.Canceled) {
		t.Fatalf("call with an ended context: got %v, want context.Canceled", err)
	}
	wantDrainingSince(map[string]int64{other: 0})
}

func TestSetCodeSandboxDrainingByName(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testSetCodeSandboxDrainingByName(t, sqlite, "24242424-2020-2020-2020-202020202020", "25252525-2121-2121-2121-212121212121")
}

// testSetCodeSandboxDrainingByName runs on both backends. The tenants must
// not exist before it runs.
func testSetCodeSandboxDrainingByName(t *testing.T, sandboxStore SandboxStore, tenantA, tenantB string) {
	t.Helper()
	now := time.Now().Unix()
	for _, id := range []string{tenantA, tenantB} {
		if err := sandboxStore.CreateTenant(&Tenant{ID: id, Name: "t", CreatedAt: now}); err != nil {
			t.Fatalf("create tenant: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.DeleteTenant(id) })
	}

	created := 0
	create := func(rec SandboxRecord) string {
		t.Helper()
		created++
		rec.ID = fmt.Sprintf("drain-name-%d-%s", created, tenantA)
		rec.Status, rec.CreatedAt, rec.LastActiveAt, rec.OptionsHash = "running", now, now, "h"
		if err := sandboxStore.Create(&rec); err != nil {
			t.Fatalf("create %s: %v", rec.Name, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
		return rec.ID
	}
	// Each sandbox gets this time between its draining_since and its
	// drain_deadline.
	const gracePeriod = 90
	drainedBefore := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1", DrainingSince: now - 100, DrainDeadline: now - 100 + gracePeriod})
	first := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1"})
	ofOtherName := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n2"})
	general := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.General, Name: "n3"})
	ofOtherTenant := create(SandboxRecord{TenantID: tenantB, Kind: sandboxkind.Code, Name: "n1"})

	// setDraining returns the id of the sandbox the call made draining, or
	// the empty string, after a check of the record it returned.
	setDraining := func(name string, drainingSince int64) string {
		t.Helper()
		recs, err := sandboxStore.SetCodeSandboxDrainingByName(context.Background(), tenantA, name, drainingSince, drainingSince+gracePeriod)
		if err != nil || len(recs) > 1 {
			t.Fatalf("SetCodeSandboxDrainingByName(%s) = %v err=%v, want one sandbox at most", name, recs, err)
		}
		if len(recs) == 0 {
			return ""
		}
		rec := recs[0]
		stored, err := sandboxStore.GetAnyKind(rec.ID)
		if err != nil || stored == nil || *stored != *rec || rec.DrainingSince != drainingSince || rec.DrainDeadline != drainingSince+gracePeriod {
			t.Fatalf("returned %+v, stored %+v err=%v, want both draining since %d until %d", rec, stored, err, drainingSince, drainingSince+gracePeriod)
		}
		return rec.ID
	}
	// wantDrainingSince checks draining_since, and that drain_deadline is the
	// grace period after it, or 0 for a sandbox that is not draining.
	wantDrainingSince := func(drainingSinceByID map[string]int64) {
		t.Helper()
		for id, want := range drainingSinceByID {
			wantDeadline := int64(0)
			if want != 0 {
				wantDeadline = want + gracePeriod
			}
			rec, err := sandboxStore.GetAnyKind(id)
			if err != nil || rec == nil || rec.DrainingSince != want || rec.DrainDeadline != wantDeadline {
				t.Fatalf("%s: %+v err=%v, want draining_since %d and drain_deadline %d", id, rec, err, want, wantDeadline)
			}
		}
	}

	// Only the code sandbox of the tenant that has the name and is not
	// draining changes.
	if got := setDraining("n1", now); got != first {
		t.Fatalf("made %q draining, want %s", got, first)
	}
	wantDrainingSince(map[string]int64{first: now, drainedBefore: now - 100, ofOtherName: 0, general: 0, ofOtherTenant: 0})

	// A repeat changes nothing. The sandbox keeps its first time and its
	// first deadline.
	if got := setDraining("n1", now+50); got != "" {
		t.Fatalf("repeat made %s draining, want none", got)
	}
	wantDrainingSince(map[string]int64{first: now, drainedBefore: now - 100})

	// The name is free at once, and a later call selects only its new sandbox.
	second := create(SandboxRecord{TenantID: tenantA, Kind: sandboxkind.Code, Name: "n1"})
	if got := setDraining("n1", now+60); got != second {
		t.Fatalf("made %q draining, want %s", got, second)
	}
	wantDrainingSince(map[string]int64{first: now, second: now + 60})

	// The name of a general sandbox and an unknown name select no sandbox.
	for _, noCodeSandbox := range []string{"n3", "missing", ""} {
		if got := setDraining(noCodeSandbox, now); got != "" {
			t.Fatalf("name %q made %s draining, want none", noCodeSandbox, got)
		}
	}
	wantDrainingSince(map[string]int64{general: 0})

	// A time of 0 or less is an error and changes nothing.
	for _, notATime := range []int64{0, -1} {
		recs, err := sandboxStore.SetCodeSandboxDrainingByName(context.Background(), tenantA, "n2", notATime, now)
		if !errors.Is(err, errInvalidDrainingSince) || recs != nil {
			t.Fatalf("draining since %d: returned %v err=%v, want errInvalidDrainingSince", notATime, recs, err)
		}
	}
	// So is a deadline before the time.
	if recs, err := sandboxStore.SetCodeSandboxDrainingByName(context.Background(), tenantA, "n2", now, now-1); !errors.Is(err, errInvalidDrainDeadline) || recs != nil {
		t.Fatalf("deadline before the time: returned %v err=%v, want errInvalidDrainDeadline", recs, err)
	}

	// A call whose context has ended fails and changes nothing.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sandboxStore.SetCodeSandboxDrainingByName(ended, tenantA, "n2", now, now+gracePeriod); !errors.Is(err, context.Canceled) {
		t.Fatalf("call with an ended context: got %v, want context.Canceled", err)
	}
	wantDrainingSince(map[string]int64{ofOtherName: 0, ofOtherTenant: 0})
}

func TestListCodeSandboxesPastDrainDeadline(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testListCodeSandboxesPastDrainDeadline(t, sqlite, "draining")
}

// testListCodeSandboxesPastDrainDeadline runs on both backends. Other tests can
// share the database, so it looks only at the sandboxes it creates. Their ids
// start with prefix.
func testListCodeSandboxesPastDrainDeadline(t *testing.T, sandboxStore SandboxStore, prefix string) {
	t.Helper()
	const now = int64(1000)
	for _, sandbox := range []struct {
		name          string
		kind          sandboxkind.Kind
		drainDeadline int64
	}{
		{name: "before", kind: sandboxkind.Code, drainDeadline: now - 1},
		{name: "at-deadline", kind: sandboxkind.Code, drainDeadline: now},
		{name: "after", kind: sandboxkind.Code, drainDeadline: now + 1},
		{name: "not-draining", kind: sandboxkind.Code},
		{name: "general", kind: sandboxkind.General, drainDeadline: now - 1},
	} {
		rec := SandboxRecord{
			ID: prefix + "-" + sandbox.name, Status: "running", CreatedAt: 1, LastActiveAt: 1,
			TenantID: AdminTenantID, Kind: sandbox.kind, DrainDeadline: sandbox.drainDeadline,
		}
		if sandbox.drainDeadline != 0 {
			rec.DrainingSince = 1
		}
		if sandbox.kind == sandboxkind.Code {
			rec.Name, rec.OptionsHash = rec.ID, "h"
		}
		if err := sandboxStore.Create(&rec); err != nil {
			t.Fatalf("create %s: %v", sandbox.name, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(rec.ID) })
	}

	recs, err := sandboxStore.ListCodeSandboxesPastDrainDeadline(now)
	if err != nil {
		t.Fatalf("ListCodeSandboxesPastDrainDeadline: %v", err)
	}
	var got []string
	for _, rec := range recs {
		if !strings.HasPrefix(rec.ID, prefix+"-") {
			continue
		}
		stored, err := sandboxStore.GetAnyKind(rec.ID)
		if err != nil || stored == nil || *stored != *rec {
			t.Fatalf("listed %+v, stored %+v err=%v, want the same record", rec, stored, err)
		}
		got = append(got, rec.ID)
	}
	slices.Sort(got)
	if want := []string{prefix + "-at-deadline", prefix + "-before"}; !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

func TestListForIdleReapDeleteAndStop(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()

	old := int64(100)
	recent := int64(500)
	ctl := "runner:9091"

	must := func(record *SandboxRecord) {
		t.Helper()
		if err := sqlite.Create(record); err != nil {
			t.Fatalf("create: %v", err)
		}
	}
	must(&SandboxRecord{
		ID: "a-run-old", Status: "running", CreatedAt: 1, LastActiveAt: old,
		RunnerControlGRPCAddr: ctl, RunnerHTTPBase: "http://x",
		Kind: sandboxkind.General,
	})
	must(&SandboxRecord{
		ID: "b-stop-old", Status: "stopped", CreatedAt: 2, LastActiveAt: old,
		RunnerControlGRPCAddr: ctl, RunnerHTTPBase: "http://x",
		Kind: sandboxkind.General,
	})
	must(&SandboxRecord{
		ID: "c-run-recent", Status: "running", CreatedAt: 3, LastActiveAt: recent,
		RunnerControlGRPCAddr: ctl, RunnerHTTPBase: "http://x",
		Kind: sandboxkind.General,
	})
	must(&SandboxRecord{
		ID: "d-eph-old", Status: "running", CreatedAt: 4, LastActiveAt: old,
		RunnerControlGRPCAddr: ctl, RunnerHTTPBase: "http://x", Ephemeral: true,
		Kind: sandboxkind.General,
	})

	cutoff := int64(200)
	delRows, err := sqlite.ListForIdleReapDelete(cutoff)
	if err != nil {
		t.Fatalf("ListForIdleReapDelete: %v", err)
	}
	ids := make([]string, 0, len(delRows))
	for _, record := range delRows {
		ids = append(ids, record.ID)
	}
	// Old last_active_at: stopped row only (running rows are stop candidates).
	if len(ids) != 1 {
		t.Fatalf("delete candidates: got %d rows %v want 1 (b-stop-old)", len(ids), ids)
	}
	if ids[0] != "b-stop-old" {
		t.Fatalf("unexpected delete id %q", ids[0])
	}

	// Old running rows split by the ephemeral flag: regular ones are stop
	// candidates, ephemeral ones delete candidates.
	for _, tc := range []struct {
		ephemeral bool
		want      string
	}{{false, "a-run-old"}, {true, "d-eph-old"}} {
		stopRows, err := sqlite.ListForIdleReapStop(cutoff, tc.ephemeral)
		if err != nil {
			t.Fatalf("ListForIdleReapStop(ephemeral=%v): %v", tc.ephemeral, err)
		}
		var stopIDs []string
		for _, record := range stopRows {
			stopIDs = append(stopIDs, record.ID)
		}
		if len(stopIDs) != 1 || stopIDs[0] != tc.want {
			t.Fatalf("stop candidates (ephemeral=%v): got %v want [%s]", tc.ephemeral, stopIDs, tc.want)
		}
	}
}

func TestListForIdleCodeDelete(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = sqlite.Close() })
	testListForIdleCodeDelete(t, sqlite, "idle-code")
}

func testListForIdleCodeDelete(t *testing.T, sandboxStore SandboxStore, prefix string) {
	t.Helper()
	const cutoff = 100
	for _, candidate := range []struct {
		name         string
		kind         sandboxkind.Kind
		status       string
		ephemeral    bool
		lastActiveAt int64
		timeoutMs    int64
	}{
		{"exact", sandboxkind.Code, "running", true, 98, 2000},
		{"rounded", sandboxkind.Code, "running", true, 98, 1001},
		{"recent", sandboxkind.Code, "running", true, 99, 1001},
		{"long", sandboxkind.Code, "running", true, 95, 6000},
		{"fallback", sandboxkind.Code, "running", true, 95, 0},
		{"fallback-recent", sandboxkind.Code, "running", true, 96, 0},
		{"regular", sandboxkind.General, "running", false, 90, 0},
		{"stopped", sandboxkind.Code, "stopped", true, 90, 1},
		{"general", sandboxkind.General, "running", true, 90, 0},
	} {
		record := &SandboxRecord{
			ID: prefix + "-" + candidate.name, Kind: candidate.kind, Status: candidate.status,
			Ephemeral: candidate.ephemeral, LastActiveAt: candidate.lastActiveAt, IdleTimeoutMs: candidate.timeoutMs,
		}
		if record.Kind == sandboxkind.Code {
			record.Name = record.ID
		}
		if err := sandboxStore.Create(record); err != nil {
			t.Fatalf("create %s: %v", record.ID, err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(record.ID) })
	}
	check := func(records []*SandboxRecord, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, record := range records {
			if name, matches := strings.CutPrefix(record.ID, prefix+"-"); matches {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	records, err := sandboxStore.ListForIdleCodeDelete(cutoff, 5)
	check(records, err, "exact", "fallback", "rounded")
	records, err = sandboxStore.ListForIdleCodeDelete(cutoff, 0)
	check(records, err, "exact", "rounded")
	records, err = sandboxStore.ListForIdleReapStop(cutoff, true)
	check(records, err, "general")
	records, err = sandboxStore.ListForIdleReapStop(cutoff, false)
	check(records, err, "regular")
}

func TestRecordActivity(t *testing.T) {
	sqlite, err := New(":memory:")
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer sqlite.Close()
	testRecordActivity(t, sqlite, "activity-1")
}

// testRecordActivity runs against both backends; no id starting with prefix
// may exist yet.
func testRecordActivity(t *testing.T, sandboxStore SandboxStore, prefix string) {
	t.Helper()
	ctx := context.Background()
	firstID, secondID := prefix+"-a", prefix+"-b"
	for _, id := range []string{firstID, secondID} {
		if err := sandboxStore.Create(&SandboxRecord{Kind: sandboxkind.General, ID: id, Status: "running", CreatedAt: 100, LastActiveAt: 100}); err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = sandboxStore.Delete(id) })
	}

	type row struct {
		lastActiveAt int64
		status       string
	}
	check := func(step string, batch map[string]int64, want map[string]row) {
		t.Helper()
		if err := sandboxStore.RecordActivity(ctx, batch); err != nil {
			t.Fatalf("%s: record activity: %v", step, err)
		}
		for id, wantRow := range want {
			got, err := sandboxStore.GetAnyKind(id)
			if err != nil || got == nil {
				t.Fatalf("%s: get %s: %+v err=%v", step, id, got, err)
			}
			if got.LastActiveAt != wantRow.lastActiveAt || got.Status != wantRow.status {
				t.Fatalf("%s: %s last_active_at=%d status=%q, want %d %q", step, id, got.LastActiveAt, got.Status, wantRow.lastActiveAt, wantRow.status)
			}
		}
	}

	check("newer times, and a sandbox without a row",
		map[string]int64{firstID: 200, secondID: 300, prefix + "-missing": 400},
		map[string]row{firstID: {200, "running"}, secondID: {300, "running"}})
	// Another API pod may write an older time after a newer one.
	check("same and older times",
		map[string]int64{firstID: 200, secondID: 250},
		map[string]row{firstID: {200, "running"}, secondID: {300, "running"}})

	if err := sandboxStore.UpdateStatus(firstID, "stopped"); err != nil {
		t.Fatalf("update status: %v", err)
	}
	// A wake: running again, without moving the time back.
	check("older time on a stopped row",
		map[string]int64{firstID: 150},
		map[string]row{firstID: {200, "running"}, secondID: {300, "running"}})

	check("nothing", map[string]int64{}, map[string]row{firstID: {200, "running"}})
}
