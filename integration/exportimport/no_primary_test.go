//go:build integration

package exportimport

import (
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/testutil"
	"github.com/mongodb/mongo-tools/mongoimport"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestImportFailsWithoutAPrimary checks that mongoimport reports a failure when
// there is no primary to write to, rather than exiting as if it had succeeded.
// That was TOOLS-690, and the failure that ticket was about came back from a
// mongos that could not find a shard primary, so two of the cases below write
// through one. Every server involved is one the test starts, so nothing it does
// can leave the deployment the rest of the suite shares without a primary.
func (s *ExportImportSuite) TestImportFailsWithoutAPrimary() {
	importFile := s.writeBasicImportFile()

	s.Run("a replica set member with no primary", func() {
		// Started with --replSet but never initiated, so the member belongs to a set
		// that has no primary and never elects one.
		mongod := s.StartThrowawayMongod("--replSet", "importHasNoPrimary")

		err := s.expectFailingImportAgainstHost(mongod.Host, importFile)
		s.Require().NotNil(err, "mongoimport fails when the set has no primary")
		s.Assert().Regexp(
			noPrimaryErrors,
			err.Error(),
			"mongoimport reports that it could not find a primary",
		)
	})

	s.Run("a port with no server on it", func() {
		host := net.JoinHostPort("localhost", s.FreePort())

		err := s.expectFailingImportAgainstHost(host, importFile)
		s.Require().NotNil(err, "mongoimport fails when nothing is listening")
		s.Assert().Regexp(
			noPrimaryErrors,
			err.Error(),
			"mongoimport reports that it could not reach a server",
		)
	})

	s.Run("a mongos whose shard has no primary", func() {
		s.skipUnlessImportFailsThroughMongos()

		cluster := s.StartThrowawayShardedCluster()

		// A single-node set cannot elect a replacement, so a forced step-down
		// leaves it without a primary for the step-down period. Stepping down
		// also drops the connection that ran the command, so the command's own
		// error is expected: whether the step-down took is what the wait below
		// sees, and the error is kept only for the log, because a step-down that
		// never happened otherwise surfaces as that wait timing out.
		stepDownErr := cluster.Shard.Client.Database("admin").RunCommand(s.Context(), bson.D{
			{"replSetStepDown", noPrimaryStepDownSeconds},
			{"force", true},
		}).Err()
		s.T().Logf("replSetStepDown returned: %v", stepDownErr)

		s.Require().Eventually(func() bool {
			var result struct {
				IsMaster bool `bson:"ismaster"`
			}
			err := cluster.Shard.Client.Database("admin").
				RunCommand(s.Context(), bson.D{{"isMaster", 1}}).Decode(&result)
			return err == nil && !result.IsMaster
		}, noPrimaryStateTimeout, noPrimaryPollInterval, "the shard's primary steps down")

		err := s.expectFailingImportAgainstHost(cluster.Mongos.Host, importFile)
		s.Require().NotNil(err, "mongoimport fails when the shard has no primary")
		s.Assert().Regexp(
			noPrimaryThroughMongos,
			err.Error(),
			"mongoimport reports that the shard has no primary",
		)
	})

	s.Run("a mongos whose shard is down", func() {
		s.skipUnlessImportFailsThroughMongos()

		cluster := s.StartThrowawayShardedCluster()

		s.Require().NoError(cluster.Shard.Process.Kill(), "can stop the shard")
		s.Require().Eventually(func() bool {
			conn, err := net.DialTimeout("tcp", cluster.Shard.Host, noPrimaryPollInterval)
			if err != nil {
				return true
			}
			_ = conn.Close()

			return false
		}, noPrimaryStateTimeout, noPrimaryPollInterval, "the shard stops listening")

		err := s.expectFailingImportAgainstHost(cluster.Mongos.Host, importFile)
		s.Require().NotNil(err, "mongoimport fails when the shard is down")
		s.Assert().Regexp(
			noPrimaryThroughMongos,
			err.Error(),
			"mongoimport reports that the shard is down",
		)
	})
}

// skipUnlessImportFailsThroughMongos skips the mongos-facing cases on 8.2 and
// newer. There mongoimport does not fail through a mongos whose shard cannot
// take the write at all: the write is retried indefinitely (TOOLS-4513), so
// there is no failure for these cases to assert, and waiting for one only ends
// at the test binary's timeout. They run where the failure still comes back.
func (s *ExportImportSuite) skipUnlessImportFailsThroughMongos() {
	sessionProvider, _, err := testutil.GetBareSessionProvider(s.T())
	s.Require().NoError(err, "getting a session provider")

	serverVersion, err := sessionProvider.ServerVersionArray()
	s.Require().NoError(err, "getting the server version")

	if serverVersion.GTE(db.Version{8, 2, 0}) {
		s.T().Skipf(
			"mongoimport retries forever against a mongos whose shard cannot take the" +
				" write on this server (TOOLS-4513), so there is no failure to assert",
		)
	}
}

// noPrimaryErrors matches how the driver reports having no server it can write
// to. Which wording surfaces depends on whether the server answered at all, so
// both the server-selection wording and a refused connection are accepted.
var noPrimaryErrors = regexp.MustCompile(
	`(?i)server selection|no primary|not (primary|master)|connection refused|could not connect`,
)

// noPrimaryThroughMongos matches how a mongos reports that the shard it routed
// to cannot take the write -- whether that surfaces on the write itself or
// while creating the database the first write would land in, and whichever
// server version's wording it is. It is deliberately narrower than
// noPrimaryErrors: a mongos that cannot be reached at all fails with the
// driver's wordings, and passing on one of those would mean the case had
// tested nothing about routing.
var noPrimaryThroughMongos = regexp.MustCompile(
	`(?i)no primary|not (primary|master)|could not contact primary|unable to target|unable to notify any shard|could not find host matching read preference`,
)

// expectFailingImportAgainstHost runs an import directly against one host with a short server
// selection timeout, so a host that can never accept the write fails instead of waiting out the
// default.
func (s *ExportImportSuite) expectFailingImportAgainstHost(host, path string) error {
	args := []string{
		"--host", host,
		"--serverSelectionTimeout", strconv.Itoa(noPrimarySelectionTimeoutSeconds),
		"--db", s.DBName(),
		"--collection", "doesNotMatterBecauseThisShouldFail",
		"--file", path,
	}

	opts, err := mongoimport.ParseOptions(args, "", "")
	s.Require().NoError(err, "can parse the mongoimport options")

	mi, err := mongoimport.New(opts)
	if err != nil {
		// Nothing is listening on the host in one of these cases, so the tool can
		// fail this early rather than when it comes to write.
		return err
	}
	defer mi.Close()

	_, _, err = mi.ImportDocuments()

	return err
}

const noPrimarySelectionTimeoutSeconds = 2

// noPrimaryStepDownSeconds is long enough that the single-node shard cannot have
// a primary again before the test is done. Everything the test started is killed
// at teardown, so the step-down never has to expire.
const noPrimaryStepDownSeconds = 300

const (
	// noPrimaryStateTimeout bounds how long a case waits for the shard to reach
	// the state it needs, and noPrimaryPollInterval is how often it looks.
	noPrimaryStateTimeout = 30 * time.Second
	noPrimaryPollInterval = 100 * time.Millisecond
)

func (s *ExportImportSuite) writeBasicImportFile() string {
	docs, err := bson.MarshalExtJSON(bson.D{{"a", 1}, {"b", 2}}, false, false)
	s.Require().NoError(err, "can marshal the document to import")

	path := filepath.Join(s.T().TempDir(), "basic.json")
	s.Require().NoError(os.WriteFile(path, append(docs, '\n'), 0o600), "can write the import file")

	return path
}
