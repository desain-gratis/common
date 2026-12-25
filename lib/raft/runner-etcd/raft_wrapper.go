package runneretcd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/desain-gratis/common/lib/notifier"
	"github.com/desain-gratis/common/lib/notifier/impl"
	dgraft "github.com/desain-gratis/common/lib/raft"
	"go.etcd.io/etcd/client/pkg/v3/types"
	"go.etcd.io/etcd/server/v3/etcdserver/api/rafthttp"
	"go.etcd.io/etcd/server/v3/etcdserver/api/snap"
	"go.etcd.io/etcd/server/v3/storage/wal"
	"go.etcd.io/etcd/server/v3/storage/wal/walpb"
	"go.etcd.io/raft/v3"
	"go.etcd.io/raft/v3/raftpb"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
)

// TODO: IMPLEMENT RAFT STORAGE PROPERLY FOR BADGER, THIS IS JUST A QUICK HACK
// We can  start by "extending" the *raft.MemoryStorage
// Meanwhile, for POC we use this hack.
var defaultSnapshotCount uint64 = 30

var snapshotCatchUpEntriesN uint64 = 50

// TODO: naming;  it can Run(), it can Propose(), what it is?
// Raft? RaftW? Wrapper? Manager? Runner
type RaftWrapper struct {
	// todo: maybe put in config
	id       uint64
	peers    []string
	bindAddr string

	walExist bool
	join     bool

	config *raft.Config

	node      raft.Node
	transport *rafthttp.Transport

	httpServer *http.Server // used in transport

	raftStorage   *raft.MemoryStorage
	wal           *wal.WAL
	confState     *raftpb.ConfState
	snapshotIndex uint64
	appliedIndex  uint64

	proposeC    chan string               // proposed messages (k,v)
	confChangeC <-chan *raftpb.ConfChange // proposed cluster config changes
	commitC     chan *commit              // entries committed to log (k,v)
	leaderC     chan *leaderChange
	errorC      chan<- error  // errors from raft session
	stopc       chan struct{} // signals proposal channel closed

	snapRequestedC chan *raftpb.Message

	snapshotter      *snap.Snapshotter
	snapshotterReady chan *snap.Snapshotter // signals when snapshotter is ready

	getSnapshotData func() ([]byte, error)

	ApplyTopic notifier.Topic
	app        dgraft.ApplicationV2

	Logger *zap.Logger
}

func (r *RaftWrapper) ID() uint64 {
	return r.id
}

func (r *RaftWrapper) Node() raft.Node {
	return r.node
}

type commit struct {
	data       []*raftpb.Entry
	applyDoneC chan<- struct{}
}

type leaderChange struct {
	Ctx      context.Context
	Term     uint64
	LeaderID uint64
}

// Maybe we rename to ProposeSync
// TODO as well, use better encoding eg. proto type.
func (rc *RaftWrapper) Propose(ctx context.Context, value any) (any, error) {
	subID := strconv.FormatUint(rand.Uint64(), 10)

	if rc == nil {
		return nil, fmt.Errorf("empty raft instance")
	}

	sub, err := rc.ApplyTopic.Subscribe(impl.NewStandardSubscriber(func(a any) bool {
		// filter out other message
		msg, ok := a.(*dgraft.ResultV2)
		return !ok || msg.SubscriptionID != subID
	}))
	if err != nil {
		return nil, err
	}
	defer sub.Close()

	reqPayload, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}

	// entry wrapper

	data := dgraft.EntryV2{
		SourceNodeID:   rc.id,
		Data:           reqPayload,
		SubscriptionID: subID,
	}

	// todo: use proto
	wrappedPayload, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	sub.Start()

	var result *dgraft.ResultV2

	if rc.node == nil {
		return nil, err
	}

	err = rc.node.Propose(ctx, wrappedPayload)
	if err != nil {
		// dump node status to investigate, etc.
		return nil, err
	}

	msg := <-sub.Listen()

	r, ok := msg.(*dgraft.ResultV2)
	if !ok {
		return nil, fmt.Errorf("not a dgraft.ResultV2")
	}

	result = r

	if result == nil && ctx.Err() != nil {
		return result, ctx.Err()
	}

	return result.Data, result.Error
}

func (rc *RaftWrapper) ProposeAsync(ctx context.Context, value any) error {
	if rc == nil {
		return fmt.Errorf("empty raft instance")
	}

	reqPayload, err := json.Marshal(value)
	if err != nil {
		return err
	}

	// entry wrapper

	data := dgraft.EntryV2{
		SourceNodeID: rc.id,
		Data:         reqPayload,
	}

	// todo: use proto
	wrappedPayload, err := json.Marshal(data)
	if err != nil {
		return err
	}

	err = rc.node.Propose(ctx, wrappedPayload)
	if err != nil {
		return err
	}

	return nil
}

func (rc *RaftWrapper) serveRaft(ctx context.Context) {
	// send proposals over raft
	go func() {
		confChangeCount := uint64(0)

		for rc.proposeC != nil && rc.confChangeC != nil {
			select {
			case prop, ok := <-rc.proposeC:
				if !ok {
					rc.proposeC = nil
				} else {
					// blocks until accepted by raft state machine
					_ = rc.node.Propose(context.Background(), []byte(prop))
				}

			case cc, ok := <-rc.confChangeC:
				if !ok {
					rc.confChangeC = nil
				} else {
					confChangeCount++
					cc.Id = &confChangeCount
					rc.node.ProposeConfChange(context.TODO(), cc)
				}
			}
		}
		// client closed channel; shutdown raft if not already
		close(rc.stopc)
	}()

	// event loop on raft state machine updates
	go func() {
		defer log.Println("NOOO, Exiting za Ready() loop")
		var lt leaderTracker

		snap, err := rc.raftStorage.Snapshot()
		if err != nil {
			panic(err)
		}

		rc.confState = snap.Metadata.ConfState
		rc.snapshotIndex = snap.Metadata.GetIndex()
		rc.appliedIndex = snap.Metadata.GetIndex()

		defer rc.wal.Close()

		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		rm := make(chan readyMetric)

		go func() {
			tickStat := time.NewTicker(1 * time.Minute)
			defer tickStat.Stop()

			var readyStat, applyStat streamStat

			for {
				select {
				case <-rc.stopc:
					return

				case <-tickStat.C:
					log.Printf(
						"raftwrapper: advanced in 5s: ready avg=%s max=%s, apply avg=%s max=%s (n=%d)",
						readyStat.Avg(),
						readyStat.max,
						applyStat.Avg(),
						applyStat.max,
						readyStat.n,
					)

					readyStat = streamStat{}
					applyStat = streamStat{}

				case metric := <-rm:
					readyStat.Add(metric.ready)
					applyStat.Add(metric.apply)
				}
			}
		}()

		for {
			select {
			case <-ticker.C:
				rc.node.Tick()

			// store raft entries to wal, then publish over commit channel
			case rd := <-rc.node.Ready():
				t0 := time.Now() // TODO: use metric instead

				// 1. SAVE IN ADVANCE (TO DISK)
				if !raft.IsEmptySnap(rd.Snapshot) {
					// Save snapshot from raft (not from our initialization code) to disk immediately.
					// meaning: Save it inside the WAL that we have a 'snapshot entry' not necessary a full Database backup.
					err := rc.saveSnapshotToDisk(rd.Snapshot)
					if err != nil {
						log.Fatalf("ready: 1. got snapshot message, failed to saveSnapshotToDisk: %v", err)
					}
				}

				var hs *raftpb.HardState
				if !raft.IsEmptyHardState(rd.HardState) {
					hs = rd.HardState
				}

				err := rc.wal.Save(hs, rd.Entries)
				if err != nil {
					log.Fatalf("ready: 2. failed to write entries to WAL: %v", err)
				}

				// 2. LOAD TO STORAGE (TO MEMORY; since it's using the inmemory implementation)
				if !raft.IsEmptySnap(rd.Snapshot) {
					// Load the snapshot to the application
					err := rc.raftStorage.ApplySnapshot(rd.Snapshot)
					if err != nil {
						log.Fatalf("ready: 3. failed to load received snapshot in to raftStorage: %v", err)
					}

					// kv must be un sync w. snapshot in me storage
					rc.loadSnapshot(rd.Snapshot)
				}

				// 2a. Load entries (to memory as well)
				err = rc.raftStorage.Append(rd.Entries) // entries
				if err != nil {
					log.Fatalf("ready: 4. failed to append entries: %v", err)
				}

				// 3. SEND
				rc.transport.Send(rc.updateMsgSnap(rd.Messages))

				// Leadership change event
				rc.detectLeadershipChange(&lt, &rd)

				t1 := time.Now()

				// 4. APPLY
				applyDoneC, ok := rc.publishEntries(rc.entriesToApply(rd.CommittedEntries))
				if !ok {
					// rc.stop(ctx)
					log.Fatal("ready: 5. failed to publish/apply entries")
					return
				}

				// todo: maybe better if we can  make it simpler later / make it per "applied" message;
				// no need to use channel.

				// see inside this method
				rc.maybeTriggerSnapshot(applyDoneC)
				rc.maybeSendSnapshot(applyDoneC)

				applyTime := time.Since(t1)

				// TODO: important, on after apply () should be made here.

				rc.node.Advance()

				metric := readyMetric{
					ready: time.Since(t0),
					apply: applyTime,
				}

				select {
				case rm <- metric:
				default:
				}

			case err := <-rc.transport.ErrorC:
				rc.writeError(err)
				return

			case <-rc.stopc:
				err := rc.stop(ctx)
				if err != nil {
					log.Fatal("ready: 5. failed to publish/apply entries")
				}
				return
			}
		}
	}()

	// During processing of app message,
	// the app can always write-write-write-write asynchronously. INSERT to `log` table.`
	// but during scheduled time / during snapshot, we should query that `log` table, get the latest log/index written,
	// and use that as snapshot metadata.
	//
	// i think this is more efficient than using fsynced synchronous write for each message..
	// since anyway, the data already written inside the WAL.
	// we just need to replay the WAL correctly by using the actual `log` stored in our application side logic.

	// The same pattern can (and should) be applied to non clickhouse DB as well.

	// By the same logic, during initial run, we need to check whats the oldest log index inside our DB;
	// And if it's not from beginning, what to do (eg. might need to get from peers [?])
	// Where we can get one?

	// This might be redundant with the WALS...  bet its OK lets keep it separate at least for now
	// Using existing WAL implementation let's the library more flexible,
	// eg. if no need to use clickhouse, its ok. If we re-implement wal using clickhouse then its coupled to that...
	// so wal dir default impl is the way to go.
}

func (rc *RaftWrapper) detectLeadershipChange(lt *leaderTracker, rd *raft.Ready) {
	// 1) New term voids leadership.
	if hs := rd.HardState; hs != nil && hs.GetTerm() != lt.term {
		lt.term = hs.GetTerm()
		lt.loseLeadership()
	}

	// 2) SoftState change: losing StateLeader or a new Lead voids leadership.
	if ss := rd.SoftState; ss != nil {
		if lt.isLeader && !(ss.Lead == rc.id && ss.RaftState == raft.StateLeader) {
			lt.loseLeadership()
		}
		lt.isLeader = ss.Lead == rc.id && ss.RaftState == raft.StateLeader
	}

	// 3) Fire exactly once per term, when an entry of MY term commits.
	//    The first such entry is what confirms leadership.
	if lt.isLeader && lt.firedTerm != lt.term {
		for _, e := range rd.CommittedEntries {
			if e.GetTerm() == lt.term {
				lt.firedTerm = lt.term
				lt.lctx, lt.lcancel = context.WithCancel(context.Background())

				select {
				case rc.leaderC <- &leaderChange{Ctx: lt.lctx, Term: lt.term, LeaderID: rc.id}:
				case <-rc.stopc:
					return
				}
				break
			}
		}
	}
}

func (lt *leaderTracker) loseLeadership() {
	lt.isLeader = false
	if lt.lcancel != nil {
		lt.lcancel()
		lt.lcancel = nil
	}
}

// TODO: use our pattern
// allow communicate to each server
func (rc *RaftWrapper) serveTransport(ctx context.Context) {
	if rc.bindAddr == "" {
		url, err := url.Parse(rc.peers[rc.id-1]) // todo: use rc.bindAddr
		if err != nil {
			log.Fatalf("raftexample: Failed parsing URL (%v)", err)
		}
		rc.bindAddr = url.Host
	}

	// https://stackoverflow.com/questions/63676241/how-to-set-setkeepaliveperiod-on-a-tls-conn
	// 3 minutes as per the etcd's contrib/raftexample
	lc := net.ListenConfig{KeepAlive: 3 * time.Minute}
	log.Println("serveTransport: lc listen")
	ln, err := lc.Listen(ctx, "tcp", rc.bindAddr) // TODO: use proper context
	if err != nil {
		log.Fatalf("serveTransport: Failed to listen rafthttp (%v)", err)
	}

	srv := &http.Server{Handler: rc.transport.Handler()}

	rc.httpServer = srv

	go func() {
		log.Println("serveTransport: serving")
		if err := srv.Serve(ln); err != nil {
			if !errors.Is(err, http.ErrServerClosed) {
				log.Printf("serveTransport: Failed to serve rafthttp (%v)", err)
			}
		}
	}()
}

// Apply is just like "saveSnapshotToDisk", but without any snapshotting logic
// It's only writes to WAL, not to the "snapshot"
func (rc *RaftWrapper) apply(index, term uint64, confState *raftpb.ConfState, _debugDeleteMe *raftpb.Snapshot) error {
	walSnap := walpb.Snapshot{
		Index:     &index,
		Term:      &term,
		ConfState: confState,
	}

	if _debugDeleteMe != nil && _debugDeleteMe.Metadata != nil {
		rc.Logger.Info("Refactor debug: ",
			zap.Any("confState-equal", _debugDeleteMe.Metadata.ConfState.Equivalent(confState) == nil),
			zap.Any("index-equal", _debugDeleteMe.Metadata.GetIndex() == index),
			zap.Any("term-equal", _debugDeleteMe.Metadata.GetTerm() == term),
		)
	}

	// notice the difference between this and saveSnapshotToDisk
	// this one doesn't store snapshot; since we append to wal on every message.

	// Since at init, we open the wal using a *walSnap pointer, we mark it use it as our "Apply" mechanism.
	// Notice that we don't do actual "snapshotting" logic (no accompanied snapshotter.SaveSnap )
	if err := rc.wal.SaveSnapshot(&walSnap); err != nil { // basically we "apply" here; using snap.Metadata.Index here.
		return err // wal both save "entries" & the commited index
	}

	return rc.wal.ReleaseLockTo(index)
}

// Called from Ready
func (rc *RaftWrapper) saveSnapshotToDisk(snap *raftpb.Snapshot) error {
	walSnap := walpb.Snapshot{
		Index:     snap.Metadata.Index,
		Term:      snap.Metadata.Term,
		ConfState: snap.Metadata.ConfState,
	}

	// save the snapshot file before writing the snapshot to the wal.
	// This makes it possible for the snapshot file to become orphaned, but prevents
	// a WAL snapshot entry from having no corresponding snapshot file.
	// TESTING COMMENT SNAPSHOT RELATED

	// if err := rc.snapshotter.SaveSnap(snap); err != nil {
	// 	return err
	// }

	if err := rc.wal.SaveSnapshot(&walSnap); err != nil {
		return err // wal both save "entries" & the commited index
	}

	return rc.wal.ReleaseLockTo(snap.Metadata.GetIndex()) // TESTING COMMENT SNAPSHOT RELATED
}

func (rc *RaftWrapper) loadSnapshot(snapshotToSave *raftpb.Snapshot) {
	if raft.IsEmptySnap(snapshotToSave) {
		return
	}

	if snapshotToSave.Metadata.GetIndex() <= rc.appliedIndex {
		log.Fatalf("ready: snapshot index [%d] should > progress.appliedIndex [%d]", snapshotToSave.Metadata.GetIndex(), rc.appliedIndex)
	}

	log.Printf("ready: snapshot loaded")
	// IMPORTANT: this one need to be implemented since can load the snapshot from DISK.
	rc.commitC <- nil // trigger kvstore to load snapshot

	rc.confState = snapshotToSave.Metadata.ConfState
	rc.snapshotIndex = snapshotToSave.Metadata.GetIndex()
	rc.appliedIndex = snapshotToSave.Metadata.GetIndex()
}

// When there is a `raftpb.EntryConfChange` after creating the snapshot,
// then the confState included in the snapshot is out of date. so We need
// to update the confState before sending a snapshot to a follower.
func (rc *RaftWrapper) updateMsgSnap(ms []*raftpb.Message) []*raftpb.Message {
	// no need to create new pointer no...
	var messages []*raftpb.Message
	for i := 0; i < len(ms); i++ {
		if ms[i].GetType() == raftpb.MsgSnap {
			rc.Logger.Info("A SNAP MESSAG IZ COMING")
			ms[i].Snapshot.Metadata.ConfState = rc.confState
			select {
			case rc.snapRequestedC <- ms[i]:
				rc.Logger.Info("ZNAPSHOT MASHUUP")
			default:
			}
		}
		messages = append(messages, ms[i])
	}
	return messages
}

// publishEntries writes committed log entries to commit channel and returns
// whether all entries could be published.
func (rc *RaftWrapper) publishEntries(ents []*raftpb.Entry) (<-chan struct{}, bool) {
	if len(ents) == 0 {
		return nil, true
	}

	data := make([]*raftpb.Entry, 0, len(ents))
	for i := range ents {
		switch ents[i].GetType() {
		case raftpb.EntryNormal:
			if len(ents[i].Data) == 0 {
				// ignore empty messages
				break
			}
			data = append(data, ents[i])
		case raftpb.EntryConfChange:
			var cc raftpb.ConfChange
			if err := proto.Unmarshal(ents[i].Data, &cc); err != nil {
				log.Fatalf("failed to unmarshal conf change: %v", err)
			}
			rc.confState = rc.node.ApplyConfChange(&cc)
			switch cc.GetType() {
			case raftpb.ConfChangeAddNode:
				if len(cc.Context) > 0 {
					rc.transport.AddPeer(types.ID(cc.GetNodeId()), []string{string(cc.Context)})
				}
			case raftpb.ConfChangeRemoveNode:
				if cc.GetNodeId() == uint64(rc.id) {
					rc.Logger.Info("I've been removed from the cluster! Shutting down.")
					return nil, false
				}
				rc.transport.RemovePeer(types.ID(cc.GetNodeId()))
			}
		}
	}

	var applyDoneC chan struct{}

	if len(data) > 0 {
		applyDoneC = make(chan struct{}, 1)
		select {
		case rc.commitC <- &commit{data, applyDoneC}:
		case <-rc.stopc:
			return nil, false
		}
	}

	// after commit, update appliedIndex
	rc.appliedIndex = ents[len(ents)-1].GetIndex()

	return applyDoneC, true
}

func (rc *RaftWrapper) entriesToApply(ents []*raftpb.Entry) (nents []*raftpb.Entry) {
	if len(ents) == 0 {
		return ents
	}
	firstIdx := ents[0].GetIndex()
	if firstIdx > rc.appliedIndex+1 {
		log.Fatalf("first index of committed entry[%d] should <= progress.appliedIndex[%d]+1", firstIdx, rc.appliedIndex)
	}
	if rc.appliedIndex-firstIdx+1 < uint64(len(ents)) {
		nents = ents[rc.appliedIndex-firstIdx+1:]
	}
	return nents
}

func (rc *RaftWrapper) maybeTriggerSnapshot(applyDoneC <-chan struct{}) {
	if rc.appliedIndex-rc.snapshotIndex <= defaultSnapshotCount {
		return
	}

	_, ok := rc.app.(dgraft.ApplicationV2WithSnapshot)
	if !ok {
		return
	}

	t0 := time.Now()

	log.Printf("raftwrapper: trigger snapshot, waiting apply finished")

	// wait until all committed entries are applied (or server is closed)
	if applyDoneC != nil {
		select {
		case <-applyDoneC:
		case <-rc.stopc:
			return
		}
	}

	log.Printf("raftwrapper: apply done finished.. (%vs)", time.Since(t0).Seconds())

	// take a "photo" snapshot of the storage as source of truth; used by the raft framework
	// It seems it's used by Raft in Snapshot() method. In our case, it also response back to us for saving externally.
	// important to remember: all node do create snapshot, not only the leader. (etcd also do that)
	// additionally, etcd server can do force snapshot locally for storage versioning backward compability
	// but we dont do it for our usecase (at least for near future)
	rc.Logger.Info("SNAPSHOT TRIGGERED", zap.Uint64("applied-index", rc.appliedIndex))

	// // TODO:
	// var buf bytes.Buffer
	// size, err := app.WriteSnapshot(&buf)
	// if err != nil {
	// 	log.Panic(err)
	// }

	// IMPORTANT THAT THIS WAS THE METADATA, SINCE IT WILL ALL BE WRITTEN INTO MEMORY.
	// We can PIPE the whole data somewhere else, and
	// SNAPSHOT APP METADATA
	smallDataSample := []byte(`{"message": "this is only a metadata, loaded all into memory. we can configure this later~"}`)
	verifyMyLogicTmp, err := rc.raftStorage.CreateSnapshot(rc.appliedIndex, rc.confState, smallDataSample) // test with nil. we don't have "snapshot"
	if err != nil {
		panic(err)
	}

	// IMPORTANT to remember:
	// "light" snap storage (not the full DB). not sure  if we needed; I'll comment out for now
	// if err := rc.snapshotter.SaveSnap(verifyMyLogicTmp); err != nil {
	// 	panic(err)
	// }

	// Using our refactored "apply" start ---

	// this is the actual "wal" commit index
	term, err := rc.raftStorage.Term(rc.appliedIndex)
	if err != nil {
		panic(err)
	}

	// re-use the apply. code is same
	if err := rc.apply(rc.appliedIndex, term, rc.confState, verifyMyLogicTmp); err != nil {
		panic(err)
	}

	// refactored "apply" end ---

	// I thnk this one is logic for "slow" follower for them to catch up entries

	compactIndex := uint64(1)
	if rc.appliedIndex > snapshotCatchUpEntriesN {
		compactIndex = rc.appliedIndex - snapshotCatchUpEntriesN
	}

	// this is for in memory , it's ok
	if err := rc.raftStorage.Compact(compactIndex); err != nil {
		if !errors.Is(err, raft.ErrCompacted) {
			panic(err)
		}
		log.Printf("raftwrapper:  err compacting err=%v", err)
	} else {
		rc.Logger.Info("Compacted log", zap.Uint64("compact-index", compactIndex))
	}

	rc.snapshotIndex = rc.appliedIndex
}

// stop closes http, closes all channels, and stops raft.
func (rc *RaftWrapper) stop(ctx context.Context) error {
	rc.Logger.Info("RW stop: shutting down raft http")
	rc.stopHTTP(ctx) // stop the HTTP

	// "drain" first I guess,  before closing the commitC
	// I hope the .Ready() channel will stop
	rc.Logger.Info("RW stop: stopping raft")
	rc.node.Stop()
	rc.Logger.Info("RW stop: raft stopped")

	rc.Logger.Info("RW stop: closing channels")
	close(rc.commitC)
	close(rc.errorC)
	close(rc.leaderC)

	return nil
}

func (rc *RaftWrapper) stopHTTP(ctx context.Context) error {

	// Raft's transport.Stop() help us stop the long-running connection.
	// otherwise, httpServer.Shutdown() will time out.
	// I think this don't apply to the usual http flow, but we can learn (eg. to close long-runnning websocket)
	rc.Logger.Info("RW stopHTTP: stopping raft's http transport")
	rc.transport.Stop()
	rc.Logger.Info("RW stopHTTP: succcessfuly stopped raft's http transport")

	rc.Logger.Info("RW stopHTTP: stopping raft's http server")
	err := rc.httpServer.Shutdown(ctx)
	if err != nil {
		rc.Logger.Error("RW stopHTTP: err shutdown http server", zap.Any("err", err))
		return err
	}
	rc.Logger.Info("RW stopHTTP: succcessfuly shut down raft's http server")

	return nil
}

// similar to maybeTriggerSnapshot, with exception this sends the actual database data to peer; not only the metadata
func (rc *RaftWrapper) maybeSendSnapshot(applyDoneC <-chan struct{}) {
	var msg *raftpb.Message

	select {
	case snapMsg := <-rc.snapRequestedC:
		msg = snapMsg
		rc.Logger.Info("RW maybeSendSnapshot: LETS GOOOW")

	case <-rc.stopc:
		rc.Logger.Info("RW maybeSendSnapshot: loh koq stopc")
		return
	default:
		return
	}

	if msg == nil {
		rc.Logger.Info("RW maybeSendSnapshot: NIL mSG")
		return
	}

	snapApp, ok := rc.app.(dgraft.ApplicationV2Snap)
	if !ok {
		rc.Logger.Info("RW maybeSendSnapshot: not a snap")
		return
	}
	rc.Logger.Info("RW maybeSendSnapshot: is a snap")

	// wait until all committed entries are applied (or server is closed)
	if applyDoneC != nil {
		select {
		case <-applyDoneC:
			rc.Logger.Info("RW maybeSendSnapshot: apply iz done")
		case <-rc.stopc:
			rc.Logger.Info("RW maybeSendSnapshot: loh koq stopc")
			return
		}
	}

	rc.Logger.Info("RW maybeSendSnapshot: TRIGGERED")

	// let the app write synchronously, and get the filepath
	// todo: can caches the response inside, because it can becalled multiple time by raft :thinking
	snapshotPath := snapApp.SnapshotData()

	rc.Logger.Info("RW maybeSendSnapshot: finished snapshot path")

	rcl, size, err := openFile(snapshotPath)
	if err != nil {
		rc.Logger.Error("RW maybeSendSnapshot: failed to open file", zap.Any("err", err))
		return
	}

	rc.Logger.Info("RW maybeSendSnapshot: finished open snapshot by path")

	appliedIndex := rc.appliedIndex
	term, err := rc.raftStorage.Term(appliedIndex)
	if err != nil {
		rc.Logger.Error("RW maybeSendSnapshot: invalid term", zap.Any("err", err))
		return
	}

	snapshotMeta := &raftpb.Snapshot{
		Metadata: &raftpb.SnapshotMetadata{
			Index: &appliedIndex,
			Term:  &term,
			// Defensive copy as sending snapshot is async
			ConfState: proto.Clone(rc.confState).(*raftpb.ConfState),
		},
		Data: []byte{'m', 'a', 'n', 't', 'a', 'p'},
	}
	msg.Snapshot = snapshotMeta

	snapMsg := snap.NewMessage(msg, rcl, size)

	go func() {
		select {
		case ok := <-snapMsg.CloseNotify():
			// followed etcd code
			if ok {
				select {
				case <-time.After(30 * time.Second): // releaseDelayAfterSnapshot in etcd code
				case <-rc.stopc:
				}
			}

			rc.Logger.Info("RW maybeSendSnapshot: send merged snapshot")
		case <-rc.stopc:
			return
		}
	}()

	rc.Logger.Info("RW maybeSendSnapshot: sending snapshot")

	rc.transport.SendSnapshot(snapMsg)

	rc.Logger.Info("RW maybeSendSnapshot: FINISHED")
}

func openFile(path string) (io.ReadCloser, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}

	return f, info.Size(), nil
}

func (rc *RaftWrapper) writeError(err error) {
	rc.stopHTTP(context.Background())
	close(rc.commitC)
	rc.errorC <- err
	close(rc.errorC)
	rc.node.Stop()
	close(rc.leaderC)
}

type readyMetric struct {
	ready time.Duration
	apply time.Duration
}

type streamStat struct {
	n   int
	sum time.Duration
	max time.Duration
}

func (s *streamStat) Add(d time.Duration) {
	s.n++
	s.sum += d
	if d > s.max {
		s.max = d
	}
}

func (s streamStat) Avg() time.Duration {
	if s.n == 0 {
		return 0
	}
	return s.sum / time.Duration(s.n)
}
