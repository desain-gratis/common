package runneretcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"

	topicImpl "github.com/desain-gratis/common/lib/notifier/impl"
	dgraft "github.com/desain-gratis/common/lib/raft"
	"github.com/spf13/viper"
	"go.etcd.io/etcd/client/pkg/v3/fileutil"
	"go.etcd.io/etcd/client/pkg/v3/types"
	"go.etcd.io/etcd/server/v3/etcdserver/api/rafthttp"
	"go.etcd.io/etcd/server/v3/etcdserver/api/snap"
	stats "go.etcd.io/etcd/server/v3/etcdserver/api/v2stats"
	"go.etcd.io/etcd/server/v3/storage/wal"
	"go.etcd.io/etcd/server/v3/storage/wal/walpb"
	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.uber.org/zap"
)

// deprecated: use InitWithConfig
func RunWithConfig(ctx context.Context, cfgPath string, replicaID string, app dgraft.ApplicationV2) (*RaftWrapper, chan string, error) {
	return InitWithConfig(ctx, cfgPath, replicaID, app)
}

func InitWithConfig(_ context.Context, cfgPath string, replicaID string, app dgraft.ApplicationV2) (*RaftWrapper, chan string, error) {
	cfg, err := readEtcdRaftConfig(cfgPath)
	if err != nil {
		return nil, nil, err
	}

	id := cfg.GetInt("node_id")
	partitionCfg := cfg.Sub("replica").Sub(replicaID)

	cluster := partitionCfg.GetStringSlice("cluster")
	join := partitionCfg.GetBool("join")

	// todomaxxing
	// TODO: let's start in dedicated method (eg. RaftWrapper.Run())
	snapDir := fmt.Sprintf("%s/etcd-raft/%s-%d-snap", cfg.GetString("base_data_dir"), replicaID, id)
	walDir := fmt.Sprintf("%s/etcd-raft/%s-%d", cfg.GetString("base_wal_dir"), replicaID, id)
	rw, err := loadRaft(
		snapDir,
		walDir,
		id,
		cluster,
		partitionCfg.GetString("bind_address"),
		join,
		app,
	)
	if err != nil {
		return nil, nil, err
	}

	proposeOut := make(chan string)

	go func() {
		for msg := range proposeOut {
			rw.proposeC <- msg
		}
	}()

	// todo: maybe just return raw *RaftWrapper
	return rw, proposeOut, nil
}

// Start starts the raft: (1) start the raft.Node state machine, (2) start the transport
// deprecated: use Start
func (rc *RaftWrapper) Run(_ context.Context, leaderListener dgraft.LeaderListener) error {
	return rc.Start(leaderListener)
}

func (rc *RaftWrapper) Start(leaderListener dgraft.LeaderListener) error {
	ctx := context.Background() // manage our own context for more graceful shutdown

	c := &raft.Config{
		ID:                        uint64(rc.id),
		ElectionTick:              10,
		HeartbeatTick:             1,
		Storage:                   rc.raftStorage,
		MaxSizePerMsg:             1024 * 1024,
		MaxInflightMsgs:           256,
		MaxUncommittedEntriesSize: 1 << 30,
		CheckQuorum:               true,
		PreVote:                   true,
	}

	// No need to do this, since we're doing "always commit / set hard state" POC
	// at every msg; raft storage will knew already (inside WAL)

	var raftNode raft.Node
	if rc.walExist || rc.join {
		raftNode = raft.RestartNode(c)
	} else {
		rpeers := make([]raft.Peer, len(rc.peers))
		for i := range rpeers {
			rpeers[i] = raft.Peer{ID: uint64(i + 1)}
		}
		raftNode = raft.StartNode(c, rpeers)
	}

	log.Printf("raftwrapper: node status = %v", raftNode.Status().String())

	transport := &rafthttp.Transport{
		Logger:      nil, // avoid spam err; can turn on later
		ID:          types.ID(rc.id),
		ClusterID:   0x1000,
		Raft:        &transportListener{node: raftNode},
		ServerStats: stats.NewServerStats("", ""),
		LeaderStats: stats.NewLeaderStats(zap.NewExample(), strconv.FormatUint(rc.id, 10)),
		ErrorC:      make(chan error),
		Snapshotter: rc.snapshotter, // not included in raft example, but we use it since we will send snapshot separately later
	}

	rc.node = raftNode
	rc.transport = transport

	err := rc.transport.Start()
	if err != nil {
		return fmt.Errorf("raftwrapper: failed to start transport err=%w", err)
	}

	for i := range rc.peers { // right now start first and then add..
		if uint64(i+1) != rc.id {
			rc.transport.AddPeer(types.ID(i+1), []string{rc.peers[i]})
		}
	}

	go func() {
		for leaderUpdate := range rc.leaderC {
			if leaderListener == nil {
				continue
			}
			ctx := WithRaftWrapper(leaderUpdate.Ctx, rc)
			_ = leaderListener(ctx, leaderUpdate.Term, leaderUpdate.LeaderID)
		}
	}()

	ctx = WithRaftWrapper(ctx, rc)
	ctx = WithID(ctx, rc.id)

	go func() {
		for commit := range rc.commitC {

			if commit == nil {
				// TODO:
				// cancel all existing
				func() {
					// TODO: load snapshot from DISK
					// Pass it to our raft App

					// rc.snapshotter.
					latestSnapshotRef, err := rc.snapshotter.Load()
					if errors.Is(err, snap.ErrNoSnapshot) {
						return
					}
					if err != nil {
						return
					}

					snapshotIdx := latestSnapshotRef.GetMetadata().GetIndex()
					latestSnapshotDataPath, err := rc.snapshotter.DBFilePath(snapshotIdx)
					if err != nil {
						// todo: proper err handling... fatal?
						return
					}

					// for app that respect this interface, it should load the snapshot told by the app
					snapshotApp, ok := rc.app.(dgraft.ApplicationV2Snap)
					if !ok {
						return
					}

					snapshotApp.LoadSnapshotData(latestSnapshotDataPath)
				}()
				continue
			}

			for _, s := range commit.data {
				// log.Printf("index=%v term=%v data=%v\n", *s.Index, *s.Term, string(s.Data))
				var entry dgraft.EntryV2
				err := json.Unmarshal(s.Data, &entry)
				if err != nil {
					// bad data
					continue
				}

				// overwrite
				entry.Index = *s.Index
				entry.Term = *s.Term

				result, err := rc.app.OnUpdateV2(ctx, entry)

				// todo: defer apply broadcast until after hardcstate commited
				// gather result first before broadcast all.

				// (or maybe do it directly here)

				resultWrapper := &dgraft.ResultV2{
					Value:          0,
					Data:           result,
					Error:          err,
					SubscriptionID: entry.SubscriptionID,
				}

				err = rc.apply(*s.Index, *s.Term, rc.confState, nil)
				if err != nil {
					log.Panicf("ngga bisa apply, hehe %v", err)
				}

				err = rc.ApplyTopic.Broadcast(ctx, resultWrapper)
				if err != nil {
					log.Printf("should fatal")
				}
			}
			close(commit.applyDoneC)
		}
	}()

	rc.serveTransport(ctx)
	rc.serveRaft(ctx)

	return nil
}

func (rc *RaftWrapper) Shutdown(ctx context.Context) error {
	return rc.stop(ctx)
}

// todo: make proper later
type leaderTracker struct {
	term      uint64 // last term seen in HardState
	isLeader  bool   // from latest SoftState
	firedTerm uint64 // last term we already fired for

	lctx    context.Context
	lcancel func()
}

// snpadir --> DATA snapdir
// waldir --> raft wal dir & raft snapshot dir
// TODO: refactor
func loadRaft(snapdir, waldir string, id int, peers []string, bindAddr string, join bool, app dgraft.ApplicationV2) (*RaftWrapper, error) {
	if !fileutil.Exist(snapdir) {
		if err := os.MkdirAll(snapdir, 0o750); err != nil {
			log.Fatalf("raftexample: cannot create dir for snapshot %v (%v)", snapdir, err)
		}
	}

	logger := zap.NewExample()

	// Snapshotter used to store data (but we will only use for metadata to keep the size small[?])
	snapshotter := snap.New(logger, snapdir)

	// Wal snapshot + App snapshot -- loadSnapshot()
	// actually its the app snapshot.
	snapshot := &raftpb.Snapshot{}
	walExist := wal.Exist(waldir)
	if walExist {
		walSnaps, err := wal.ValidSnapshotEntries(logger, waldir)
		if err != nil {
			log.Fatalf("raftexample: error listing snapshots (%v)", err)
		}
		// load from DATA (KV) SNAPSHOT folder / snapdir dalam bentuk raftpb.Snapshot (kan dia bisa ada banyak)
		// dia di match dengan data walSnaps index & term nya match (many to many)
		// NOTE: HMM MENARIK. DIA AMBIL DARI SNAPSHOTTER, BUKAN DARI WAL.
		// bener2 cari yang sukses; DARI snapshot.
		// sekarang, mari kitalihat kalau gak peduli load snapshot; mari kita tidak overwrite;

		snapshotFromWalOnly := walSnaps[len(walSnaps)-1]
		snapshot.Metadata = &raftpb.SnapshotMetadata{}
		snapshot.Metadata.Index = snapshotFromWalOnly.Index
		snapshot.Metadata.Term = snapshotFromWalOnly.Term
		snapshot.Metadata.ConfState = snapshotFromWalOnly.ConfState

		logger.Info("LOADING FROM DISK THE WAL SNAPSHOT, WE GOT",
			zap.Any("index", snapshot.Metadata.GetIndex()),
			zap.Any("term", snapshot.Metadata.GetTerm()),
			zap.Any("confState", snapshot.Metadata.GetConfState()),
		)

		// IMPORTANT TODO: READ FROM THE ACTUAL DB SNAPSHOT
		// Update: maybe not so important, because we always use incremental snapshot at Init..
		// But we do need to respect when got a snapshot from Ready loop.

		// _snapshot, err := snapshotter.LoadNewestAvailable(walSnaps) // THIS KV SNAPSHOT DATA is obtaine inside latest walsnap.
		// if err != nil && !errors.Is(err, snap.ErrNoSnapshot) {
		// 	log.Fatalf("raftexample: error loading snapshot (%v)", err)
		// }

		// snapshot = _snapshot // apparently KV snapshot loaded here aswell; so, ngga "hanya" WAL snapshot, tapi mengandung kv
		// dan lebih tepatnya lagi, term dan index & metadata segalanya ngikutin si KV.
	}

	// openWAL
	if !walExist {
		if err := os.MkdirAll(waldir, 0o750); err != nil {
			log.Fatalf("raftexample: cannot create dir for wal (%v)", err)
		}

		w, err := wal.Create(logger, waldir, nil)
		if err != nil {
			log.Fatalf("raftexample: create wal error (%v)", err)
		}
		w.Close()
	}

	// snapshot related  related is "ready" here.
	// but we need the wal entries as well, before we can put it in storage

	// invariant up to here: WAL folder will always be there.
	// actually openning the WAL, previously only "peeking" and looking up for metadata

	walsnapForReading := walpb.Snapshot{} // for actually reading the wal entries (above code is only for the KV snapshot related logic)
	if snapshot.GetMetadata() != nil {
		walsnapForReading.Index, walsnapForReading.Term = snapshot.Metadata.Index, snapshot.Metadata.Term
	}

	log.Printf("loading WAL at term %d and index %d", walsnapForReading.GetTerm(), walsnapForReading.GetIndex())
	w, err := wal.Open(logger, waldir, &walsnapForReading)
	if err != nil {
		log.Fatalf("raftexample: error loading wal (%v)", err)
	}

	// actually read all, especially the "ENTS"
	_, st, ents, err := w.ReadAll()
	if err != nil {
		log.Fatalf("raftexample: failed to read WAL (%v)", err)
	}

	// Prepare the memory storage structure of the raft
	raftStorage := raft.NewMemoryStorage()
	if snapshot != nil { // TODO
		// notice that, it's only the "metadata"
		raftStorage.ApplySnapshot(snapshot) // walsnapshot nya di apply; artinya dimasukan kedalam core raft storage (in-memory log/journal nya)
	}

	raftStorage.SetHardState(st) // prepare to be called by the raft framework ( whatis hard state and why it's only in the wal)
	raftStorage.Append(ents)     // apply the entries (not only the "metadata"), I assume this entries are the entries after the walsnapshot

	// "replayWAL" selesai :)
	// artinya, storage sudah punya "walsnapshot" (aka metadata) utk
	// dan udah punya entries
	// siap diapakai oleh framework raft.

	// raft storage ngga punya informasi mengenai KV snapshot nya saat "start" ini.

	// kasih sinyal snapshotter ready
	// snapshotter ready, artinya KV udah bisa populate (?)
	// the snapshotter will be used in kv
	// rc.snapshotterReady <- rc.snapshotter

	rc := &RaftWrapper{
		id:       uint64(id),
		peers:    peers,
		bindAddr: bindAddr,
		app:      app,

		walExist: walExist,
		join:     join,

		raftStorage: raftStorage, // duplicate, but necessary since it's implementation is used inside (not only on the raft)
		wal:         w,           // used in internal process
		snapshotter: snapshotter, // needed as well hehe

		// input
		proposeC:    make(chan string),
		confChangeC: make(<-chan *raftpb.ConfChange),

		// node:             raftNode, // in start
		// transport:        transport,  // in start
		commitC:          make(chan *commit),
		leaderC:          make(chan *leaderChange),
		errorC:           make(chan error),
		snapshotterReady: make(chan *snap.Snapshotter, 1),
		snapRequestedC:   make(chan *raftpb.Message, 16),

		getSnapshotData: func() ([]byte, error) {
			return []byte("this is a snapshot"), nil
		},

		ApplyTopic: topicImpl.NewStandardTopic(),

		Logger: logger,
	}

	return rc, nil
}

func readEtcdRaftConfig(cfgFile string) (cfg *viper.Viper, err error) {
	f, err := os.Open(cfgFile)
	if err != nil {
		log.Fatalf("failed to open config file: %v", err)
	}

	v := viper.New()

	v.SetConfigType("yaml")
	err = v.ReadConfig(f)
	if err != nil {
		log.Fatalf("failed to read dragonboat config %v %v", cfgFile, err)
	}

	return v, nil
}

// tood: typed
const (
	raftCtxKey = "raft-ctx"
	raftIdKey  = "id"
)

func GetRaftWrapper(ctx context.Context) *RaftWrapper {
	return ctx.Value(raftCtxKey).(*RaftWrapper)
}

func WithRaftWrapper(ctx context.Context, rc *RaftWrapper) context.Context {
	return context.WithValue(ctx, raftCtxKey, rc)
}

func WithID(ctx context.Context, id uint64) context.Context {
	return context.WithValue(ctx, raftIdKey, id)
}

func GetID(ctx context.Context) uint64 {
	return ctx.Value(raftIdKey).(uint64)
}
