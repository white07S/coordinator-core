package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version  int
	name     string
	sql      string
	checksum string // of the file: an applied migration must never change
}

var migrationName = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.sql$`)

// migrations reads the embedded files, in order of their numbers. Numbers are unique; gaps are
// allowed, because branches in flight each take a number of their own (DESIGN §7).
func migrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFiles, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		m := migrationName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("store: migration file %q is not named NNNN_name.sql", e.Name())
		}
		body, err := migrationFiles.ReadFile("migrations/" + e.Name())
		if err != nil {
			return nil, err
		}
		v, _ := strconv.Atoi(m[1])
		sum := sha256.Sum256(body)
		out = append(out, migration{version: v, name: m[2], sql: string(body), checksum: hex.EncodeToString(sum[:])})
	}
	slices.SortFunc(out, func(a, b migration) int { return a.version - b.version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("store: two migrations numbered %04d", out[i].version)
		}
	}
	return out, nil
}

// LatestVersion is the highest migration this program knows.
func LatestVersion() int {
	ms := knownMigrations()
	if len(ms) == 0 {
		return 0
	}
	return ms[len(ms)-1].version
}

func knownMigrations() []migration {
	ms, err := migrations()
	if err != nil {
		panic(err) // the files are embedded at build time; a bad name is a build mistake
	}
	return ms
}

// Migrate brings the database up to LatestVersion. It must run as the database's owner role.
// Each migration commits together with its row in schema_migrations, so a crash leaves either
// both or neither; a second migrator waits on a transaction lock and then skips what is done.
// It returns the versions it applied.
func (s *Store) Migrate(ctx context.Context) ([]int, error) {
	ms, err := migrations()
	if err != nil {
		return nil, err
	}
	if err := s.createSchema(ctx); err != nil {
		return nil, err
	}
	err = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// The same lock as each migration: two first-time migrators must not both create it.
		if _, err := tx.Exec(ctx, migrateLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `create table if not exists schema_migrations (
			version    int primary key,
			name       text not null,
			checksum   text not null,
			applied_at timestamptz not null default now())`)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("store: create schema_migrations: %w", err)
	}
	var applied []int
	for _, m := range ms {
		var did bool
		err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			did = false
			if _, err := tx.Exec(ctx, migrateLock); err != nil {
				return err
			}
			var applied string
			err := tx.QueryRow(ctx, `select checksum from schema_migrations where version = $1`, m.version).Scan(&applied)
			switch {
			case err == nil:
				update, err := checkApplied(m, applied)
				if err != nil || !update {
					return err
				}
				_, err = tx.Exec(ctx, `update schema_migrations set checksum = $2 where version = $1`, m.version, m.checksum)
				return err
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
			// A file holds several statements: the simple protocol runs them in one go.
			if _, err := tx.Exec(ctx, m.sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				return fmt.Errorf("%04d_%s: %w", m.version, m.name, err)
			}
			if _, err := tx.Exec(ctx, `insert into schema_migrations (version, name, checksum) values ($1, $2, $3)`, m.version, m.name, m.checksum); err != nil {
				return err
			}
			did = true
			return nil
		})
		if err != nil {
			return applied, fmt.Errorf("store: migrate: %w", err)
		}
		if did {
			applied = append(applied, m.version)
		}
	}
	return applied, nil
}

// checkApplied refuses a migration whose file changed after it was applied: the database would
// not have what the file says. A file in reworded, applied before its rewording, is accepted, and
// update says its row is to take the new checksum.
func checkApplied(m migration, appliedChecksum string) (update bool, err error) {
	if appliedChecksum == m.checksum {
		return false, nil
	}
	if r, ok := reworded[m.version]; ok && slices.Contains(r.from, appliedChecksum) && m.checksum == r.to {
		return true, nil
	}
	return false, fmt.Errorf("%04d_%s was changed after it was applied: write a new migration instead", m.version, m.name)
}

// reworded are the migrations whose comments alone changed after they were applied. Each pins
// the checksums of its earlier texts (from) and of the file as it is (to): their SQL is the same,
// so a database that applied an earlier text is right as it is. Any other change of these files
// is refused like any other.
var reworded = map[int]struct {
	from []string
	to   string
}{
	1:  {[]string{"f017782f3871ab332741238e7755c842955565d5437cb1410550bc27fd5571b9", "e5ffe4060cb99be4499654aa362f0683cb5d0aabb737a33b27cdb87f613407a8"}, "9b3e3daf370e8038ea687ec52d613960180ffe514cd58ceab2551374baa900ab"},
	6:  {[]string{"cffc2d32c7544a452949552c604544d57598cf424e00c484fe127519d10c46d2"}, "25e1c498a0e86a2cd2549248d9d0bedf1fe0258b9bea0bdfd0bdfb0724c22e6e"},
	7:  {[]string{"a442ce5e0b7c21213de398bd33593c8c4d5db65ca24a92d4fa8bf561e1213c28"}, "9027bc741fbfa4bf1302699c9db568d842c8fceed510f82331c9b8cdaf03147b"},
	9:  {[]string{"7079c1c9c75fc06f4d8f57c261c6730cebe9a5f8d9ba8d4390a0a39077cb6012"}, "f7dbd50ba87c6fad4ebb1ae92275ca341258e975c412c384c511bc401311268a"},
	10: {[]string{"dcf07055c799ae9b58c98d4131b34b87336a50344e5b493dfb3949283a261bfb"}, "1861a887dff01cd8006826409e3d6f11a3dbbabc7f34f53e264e7faab21b1c76"},
	11: {[]string{"b14ea9ead5b7be1e87471f303209a4f8c14bd0ae2953cb1ead010a0c2350e3e2"}, "76bd61596d1262d6ac3c6592f147644e8fb74e9e2cc60a66df87a407ceab1f52"},
	12: {[]string{"8f63c4ef13dfe207337c85c494af922bc1fa2b6133b52dd564e59de00e878178"}, "7ef4fbd460a27168577b115fa5b979c1635fe8b4527b644177747fb688015500"},
	13: {[]string{"7e11106481357e322c94873d0f544582df81d89b8dddb87eb3ce4f7e6f58484e"}, "e4808f3c0afcdcc6123eb9b2a4292dd91bfe576d719e0d96c813f9df5ffe7732"},
	14: {[]string{"038b8c367eb778c6c38acfdb812f945598af59b1822ca3c2b3be42e46184a668"}, "c0900b9b54da1c17aedb5c8995274b40f139b9efe0812723e5857a67ed58ce09"},
	15: {[]string{"23e5d8dec67e35256e441dbbb740950227da4cf1f94655c72fa8f4d0607c56aa"}, "b79b595adb03683b0f56ee79e99cbdc7e2acb93f504f5f81701a66700e38a555"},
	16: {[]string{"a4c81f0cda29f20d65f675e6a9f985c880f124571f25e9964adac53ff8ec2afa"}, "5c693ae53ff45a9930e5754aedbe1be603916bf1e03d6d2b6fa1a6bfe25d9c26"},
	17: {[]string{"b38fe58eabab82a84878b98ba81d15c40e97173c9d00df155602a7b465e1a76e"}, "f76dafcd5db756ad08779ae450c39de14b6fad0e58cf7ddaf52f20037f7032bc"},
	18: {[]string{"d94aba4995858ec22c35ae458c5cbecd6f6e275d80ddf893622244f9579a5b8a"}, "19bc5ee1da42a14a1381edd188182eb05a5c2578b7a51da32ba2a538b9a0a3be"},
	19: {[]string{"1900d876c395bffd40256a7559b2f4592b74a0514f6784a155d5a7c1b0539995", "1881a3928740ea520c6b3bc81eb157aa42db5814328f69f82fea95aaf7e16666"}, "cd7265596bd7c9e10c4b6614d8b4a033910cd0bf1b6739a412cc6f0be17819be"},
	20: {[]string{"d8eda39cd556a7f62ef6fe3cb3bafe017a0d8174e41ee7a407adee42ff6d02da"}, "35b868fae59ab9a36a99a68e5b25ac1577015e266e29882c0e8fa3688e47ca3d"},
	21: {[]string{"f302ec985f385c34488ed921ae04ecccbd172b261c895f38fc68ad351801a441"}, "8501338965b3968f1214b924f17efba108a6e2fce5571b5f85264998ea35fd7c"},
	22: {[]string{"277ce23ef13c18c104f0b2a5077d332e554e93aeacde54d3290e761738e4f7bb"}, "fcf522170ef1c2151dba9802af76bc2f9bdcfcfe4ad93a59b0f04a870bd40b65"},
	24: {[]string{"fa62f2c129064643b43babfae82f36306e38acb3ef76d71b59259657b655df0f"}, "46dbca85a9721a4dc34ff46bd97701dda3c8782697248a9e4e42ca8c6f99a6ca"},
	25: {[]string{"015771fd102bff6235dcf88eda7c17373228a9201913779702307a01d5951279"}, "62b4b3638cac384e50a5bda895410d8f663a6689ae252c4be27632a460df2ad6"},
	26: {[]string{"524e2b19ae046cabd884679c77684303c421174f4cf09a3204b4fdb370665274"}, "5f9f96fb23b21e5f1cd3a59de62628112a1172705f482c266ecba34546aed5d8"},
	28: {[]string{"264828fa3f72a8fdf0d1131798bc939841c40bd5c69689bb51b9f9efec28eb5c"}, "7b5bf004338982449c63ac9734f95160db77002d923ecacf1827bd8bb7b23251"},
	29: {[]string{"60e8a411bdb10842a643d59100aa09318523c28b83a173d93da86486d4c6a1ec"}, "6411ba003e116ade231266235796ccd2c97d036a50205fb02d5e7aae80dc7788"},
	30: {[]string{"f93be069ba9ab79d326a7f9d48030e0ecc377b208dbbc36decb4610bd8fbe771"}, "81f246394d67d9c88dda8560d12ea44fec0072105ea214e942cf84b740c89a8c"},
	31: {[]string{"b6a5a835dc9be35696b5176579d03c1e3005da1b4ecbe61f89771c8769e511d0"}, "f0982c8c8b6116b53e229e1e27aac91d9cf22b42239672d69258416101868d85"},
	32: {[]string{"41f46728eacde9a5bd90a60ec8fea5fb21e4e34dec01d8b09cbe74fb8a094180"}, "7516083cdfcc089235b7a1a2d9678cb3b55693bd833b6b98282960976358cf88"},
	33: {[]string{"9005ba3ba9f8424ed5f71f53c29d021940ad9482f4d4cf92e0f9390f635b5fc4"}, "2e0fef23811eb0c3018a1f577733f099fe1af258e3ad99addd61cc70c69ad411"},
	34: {[]string{"406d030e58ef4736d7260beaa1cf7e2bd96744138405d3d0e1e65197a09355ab"}, "49a8f0481617e840865eb28caa60408597c57e2de9bb8075d0c49f262f28bccb"},
	35: {[]string{"f70ae6d9006d01ef4f3d58f1f3cb92104551e572f5dc71a3dce77aeca48ba682"}, "e5c381ac124b884e66b8f7e6f839663b9a00995a00e3a75ba028174b1a8a7298"},
	36: {[]string{"cd07443c3f195b20d7e1ca8445aebd14a71879f3d91dd0a2f44828adcf9f3d37"}, "9cbbbd6c0a0f55da841e5b106048c057537882941c6df284e377b59466d1d402"},
	37: {[]string{"ae7f4f4db5af458e4b05469c9986669c83ec76bddb0c1a42320a541349fda4fa"}, "536c0199cf7ab8e0289f41467d729344b1a68a8e46c2d4fcbefa2c792f0e32a4"},
	38: {[]string{"c62cc1bcc08016ce12ffc8fe8b494b1a4d3c905f936d10fb5043f7f6629646ef"}, "dc036317a7307502db45c90f232eaad1deb4b336c18e4d5fc2e2ec0b15d58dce"},
	39: {[]string{"953a6b38360a97fe22cc5bd67be3f50f671720237ade31d962dc9f8a676748ab"}, "d4b97493c2808ac9ed38046f7c163c3878c7ccc18fbb6ece12d7c8ce5c2c42eb"},
}

// migrateLock serialises migrators for the length of one transaction (a session lock would not
// survive the pooler).
const migrateLock = `select pg_advisory_xact_lock(hashtext('coordinator.migrate'))`

// SchemaVersion is the highest migration applied to the database, 0 if none.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `select to_regclass('schema_migrations') is not null`).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			v = 0
			return nil
		}
		return tx.QueryRow(ctx, `select coalesce(max(version), 0) from schema_migrations`).Scan(&v)
	})
	return v, err
}

// ErrSchemaNewer and ErrSchemaOlder are CheckSchema's refusals.
var (
	ErrSchemaNewer = errors.New("the database's schema is newer than this program")
	ErrSchemaOlder = errors.New("the database's schema is older than this program: run its migrations (`coordinator migrate`)")
)

// CheckSchema refuses to let the program run on a schema other than the one it was built for
// (DESIGN §6, start step 1): every migration it knows must be applied, and none it does not know.
func (s *Store) CheckSchema(ctx context.Context) error {
	var applied []int
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `select to_regclass('schema_migrations') is not null`).Scan(&exists); err != nil || !exists {
			applied = nil
			return err
		}
		rows, err := tx.Query(ctx, `select version from schema_migrations order by version`)
		if err != nil {
			return err
		}
		applied, err = pgx.CollectRows(rows, pgx.RowTo[int])
		return err
	})
	if err != nil {
		return err
	}
	var known []int
	for _, m := range knownMigrations() {
		known = append(known, m.version)
	}
	return compareSchema(applied, known)
}

// compareSchema compares the versions applied to the database with those the program knows.
func compareSchema(applied, known []int) error {
	for _, v := range applied {
		if !slices.Contains(known, v) {
			return fmt.Errorf("%w (it has %04d)", ErrSchemaNewer, v)
		}
	}
	for _, v := range known {
		if !slices.Contains(applied, v) {
			return fmt.Errorf("%w (%04d is not applied)", ErrSchemaOlder, v)
		}
	}
	return nil
}

// createSchema makes the session's schema if it is not public, and lets the database's app and
// read-only roles use it (public's grants are the platform's; a schema of our own needs its own).
// Its own transaction: objects created in the same transaction as the schema would go to public.
func (s *Store) createSchema(ctx context.Context) error {
	if s.session.Schema == "" || s.session.Schema == "public" {
		return nil
	}
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var db string
		if err := tx.QueryRow(ctx, `select current_database()`).Scan(&db); err != nil {
			return err
		}
		schema := pgx.Identifier{s.session.Schema}.Sanitize()
		app, ro := pgx.Identifier{db + "_app"}.Sanitize(), pgx.Identifier{db + "_ro"}.Sanitize()
		for _, q := range []string{
			// Extensions stay in public, shared by every schema (on a fresh database the first
			// migration into this schema would otherwise install pg_trgm here).
			`create extension if not exists pg_trgm with schema public`,
			`create schema if not exists ` + schema,
			`grant usage on schema ` + schema + ` to ` + app + `, ` + ro,
			`alter default privileges in schema ` + schema + ` grant select, insert, update, delete on tables to ` + app,
			`alter default privileges in schema ` + schema + ` grant usage, select on sequences to ` + app,
			`alter default privileges in schema ` + schema + ` grant select on tables to ` + ro,
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return fmt.Errorf("store: schema %s: %w", s.session.Schema, err)
			}
		}
		return nil
	})
}
