package sharedsuite

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/mongodb-labs/migration-tools/synctools"
	"github.com/mongodb/mongo-tools/common/db"
	"github.com/mongodb/mongo-tools/common/options"
	"github.com/mongodb/mongo-tools/release/platform"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ThrowawayMongod is a server the test owns -- a mongod, or the mongos of a
// throwaway sharded cluster -- so it can be killed, left uninitiated, or
// otherwise mistreated without disturbing the deployment the rest of the suite
// shares.
type ThrowawayMongod struct {
	Process *os.Process
	Host    string
	Client  *mongo.Client
	Stderr  *synctools.Buffer
}

// ThrowawayShardedCluster is a sharded cluster the test owns: a one-node
// config-server replica set, a one-node shard, and a mongos routing between
// them. It exists for tests that need a mongos whose shard cannot take writes,
// a state the deployment the rest of the suite shares must never be left in.
// Everything in it is killed when the test ends.
type ThrowawayShardedCluster struct {
	Config *ThrowawayMongod
	Shard  *ThrowawayMongod
	Mongos *ThrowawayMongod
}

// StartThrowawayShardedCluster starts a small sharded cluster of the suite's own
// and waits until its mongos can route to its shard. The shard is a single-node
// replica set, so stepping its one member down, or stopping it, leaves the
// cluster with no primary that can take a write.
func (s *IntegrationSuite) StartThrowawayShardedCluster() *ThrowawayShardedCluster {
	const configSetName = "throwawayConfigServers"
	const shardSetName = "throwawayShard"

	// Resolved before anything starts, so that an environment with no mongos to
	// build the router from skips without leaving servers behind.
	binary := s.mongosBinary()

	config := s.StartThrowawayMongod("--configsvr", "--replSet", configSetName)
	s.initiateThrowawayReplicaSet(config, bson.D{
		{"_id", configSetName},
		{"configsvr", true},
		{"members", bson.A{bson.D{{"_id", 0}, {"host", config.Host}}}},
	})

	shard := s.StartThrowawayMongod("--shardsvr", "--replSet", shardSetName)
	s.initiateThrowawayReplicaSet(shard, bson.D{
		{"_id", shardSetName},
		{"members", bson.A{bson.D{{"_id", 0}, {"host", shard.Host}}}},
	})

	// The mongos keeps no data of its own, so it takes no dbpath.
	mongos := s.startThrowawayServer(
		"mongos",
		binary,
		"--configdb", configSetName+"/"+config.Host,
	)

	// The mongos only accepts the shard once it has loaded the config servers'
	// metadata, which it does on its own schedule after it starts answering.
	var addShardErr error
	s.Require().Eventually(func() bool {
		addShardErr = mongos.Client.Database("admin").RunCommand(s.Context(), bson.D{
			{"addShard", shardSetName + "/" + shard.Host},
		}).Err()
		return addShardErr == nil
	}, mongodStartupTimeout, mongodPollInterval,
		"can add the shard through the mongos, last error %v; the mongos's stderr was:\n%s",
		addShardErr, mongos.Stderr,
	)

	return &ThrowawayShardedCluster{Config: config, Shard: shard, Mongos: mongos}
}

// initiateThrowawayReplicaSet initiates a single-node replica set on a throwaway
// server and waits for the node to become its primary, so that whatever needs a
// primary to exist -- a shard being added, or the config servers a mongos reads
// -- has one.
func (s *IntegrationSuite) initiateThrowawayReplicaSet(server *ThrowawayMongod, config bson.D) {
	s.Require().NoError(
		server.Client.Database("admin").
			RunCommand(s.Context(), bson.D{{"replSetInitiate", config}}).Err(),
		"can initiate the replica set on %s; its stderr was:\n%s", server.Host, server.Stderr,
	)

	// isMaster rather than hello because the servers this runs against include
	// versions older than 5.0, where hello does not exist.
	s.Require().Eventually(func() bool {
		var result struct {
			IsMaster bool `bson:"ismaster"`
		}
		err := server.Client.Database("admin").
			RunCommand(s.Context(), bson.D{{"isMaster", 1}}).Decode(&result)
		return err == nil && result.IsMaster
	}, mongodStartupTimeout, mongodPollInterval,
		"the replica set on %s elects its primary; its stderr was:\n%s", server.Host, server.Stderr,
	)
}

// StartThrowawayMongod starts a mongod of the suite's own with the given extra
// arguments, and waits for it to answer. It is killed when the test ends.
func (s *IntegrationSuite) StartThrowawayMongod(extraArgs ...string) *ThrowawayMongod {
	// No auth and no TLS, whatever the deployment under test uses: nothing else
	// connects to this server, and the caller builds its own arguments for it.
	return s.startThrowawayServer(
		"mongod",
		s.mongodBinary(),
		append([]string{"--dbpath", s.T().TempDir()}, extraArgs...)...,
	)
}

// startThrowawayServer runs one server of the suite's own on a port of its own
// and waits for it to answer. It is killed when the test ends.
func (s *IntegrationSuite) startThrowawayServer(
	kind, binary string,
	args ...string,
) *ThrowawayMongod {
	port := s.FreePort()
	cmd := exec.CommandContext(
		s.Context(), binary, append([]string{"--port", port, "--bind_ip", "localhost"}, args...)...,
	)

	// Kept so that a server which refuses to start can say why, instead of the
	// test only reporting that it never came up.
	stderr := &synctools.Buffer{}
	cmd.Stderr = stderr

	s.Require().NoError(cmd.Start(), "can start a %s of our own from %s", kind, binary)

	server := &ThrowawayMongod{
		Process: cmd.Process,
		Host:    net.JoinHostPort("localhost", port),
		Stderr:  stderr,
	}
	s.T().Cleanup(func() {
		// A test that kills this process itself has already done so; this is for
		// every other path.
		_ = server.Process.Kill()
		_ = cmd.Wait()
	})

	server.Client = s.waitForServer(kind, server)

	return server
}

// mongosBinary returns the path to a mongos, taken from wherever mongodBinary
// found a mongod: the server binaries are installed together, so wherever
// there is a mongod there is a mongos.
func (s *IntegrationSuite) mongosBinary() string {
	mongos := filepath.Join(filepath.Dir(s.mongodBinary()), "mongos"+platform.GetLocalBinaryExt())
	if _, err := os.Stat(mongos); err != nil {
		s.T().Skipf(
			"skipping because this test starts a mongos of its own and there is none at %s", mongos,
		)
	}

	return mongos
}

// mongodBinary returns the path to a mongod the suite can start. CI downloads one
// alongside the built tools and nothing tells the test where it is, so the default
// is a path relative to the directory go test runs in, which is the package
// directory of the test that called this, not of this file. That is two levels
// down from the repo root for every caller under integration/, and a caller at
// another depth has to set the environment variable instead.
func (s *IntegrationSuite) mongodBinary() string {
	if fromEnv := os.Getenv(mongodBinaryEnvVar); fromEnv != "" {
		return fromEnv
	}

	binary := filepath.Join("..", "..", "bin", "mongod"+platform.GetLocalBinaryExt())
	if _, err := os.Stat(binary); err == nil {
		return binary
	}

	onPath, err := exec.LookPath("mongod")
	if err == nil {
		return onPath
	}

	s.T().Skipf(
		"skipping because this test starts a mongod of its own and there is none at %s,"+
			" none on the PATH, and %s is not set",
		binary,
		mongodBinaryEnvVar,
	)

	return ""
}

const mongodBinaryEnvVar = "TOOLS_TESTING_MONGOD_BINARY"

// FreePort returns a port nothing is listening on, by taking one from the operating
// system and handing it straight back. Something else could claim it in between, in
// which case mongod fails to bind and the test reports that it never came up.
func (s *IntegrationSuite) FreePort() string {
	listener, err := net.Listen("tcp", "localhost:0")
	s.Require().NoError(err, "can find a free port to start a mongod on")
	defer func() {
		s.Require().NoError(listener.Close(), "can release the port again")
	}()

	_, port, err := net.SplitHostPort(listener.Addr().String())
	s.Require().NoError(err, "can read the port back out of the listener's address")

	return port
}

// waitForServer returns a client for a throwaway server that is answering. It
// pings rather than selecting a writable server, so that it also comes back for
// servers that cannot take writes: a mongos whose shard is down, or a replica
// set member that has no primary.
func (s *IntegrationSuite) waitForServer(kind string, server *ThrowawayMongod) *mongo.Client {
	client := s.throwawayClient(server.Host)
	s.Require().Eventually(
		func() bool { return client.Ping(s.Context(), nil) == nil },
		mongodStartupTimeout,
		mongodPollInterval,
		"the %s started on %s comes up; its stderr was:\n%s",
		kind,
		server.Host,
		server.Stderr,
	)
	s.T().Cleanup(func() {
		// The server this client is connected to may be dead by the time the test
		// ends, so a failure to disconnect from it is not a failure of the test.
		_ = client.Disconnect(s.Context())
	})

	return client
}

const (
	mongodStartupTimeout = 30 * time.Second
	mongodPollInterval   = 100 * time.Millisecond
)

// throwawayClient connects to a server that has neither auth nor TLS, whatever the
// deployment the suite otherwise talks to requires. It connects directly, so it
// does not need the server to be part of a working replica set.
func (s *IntegrationSuite) throwawayClient(host string) *mongo.Client {
	toolOptions := &options.ToolOptions{
		Connection: &options.Connection{Host: host},
		Auth:       &options.Auth{},
		SSL:        &options.SSL{},
		Namespace:  &options.Namespace{},
		URI:        &options.URI{},
	}
	s.Require().NoError(
		toolOptions.NormalizeOptionsAndURI(),
		"can normalize options for the throwaway mongod",
	)

	sessionProvider, err := db.NewSessionProvider(*toolOptions)
	s.Require().NoError(err, "can build a session provider for the throwaway mongod")

	client, err := sessionProvider.GetSession()
	s.Require().NoError(err, "can get a session for the throwaway mongod")

	return client
}
