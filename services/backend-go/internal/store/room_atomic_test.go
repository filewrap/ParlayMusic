package store

import (
	bolt "go.etcd.io/bbolt"
	"parlay/backend-go/internal/model"
	"testing"
)

func TestRoomAndQueueCommitOrRollBackTogether(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state := model.RoomState{ChatID: 12, Volume: 25, Queue: []model.QueueItem{{Track: model.Track{ID: "first"}}}}
	if err := s.PutRoomAndQueue(state); err != nil {
		t.Fatal(err)
	}
	q, err := s.GetQueue(12)
	if err != nil || len(q) != 1 || q[0].Track.ID != "first" {
		t.Fatal(q, err)
	}
	// An incompatible persisted queue key makes the second half of this
	// transaction fail after the room write. The previous room must survive.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketQueue)
		if err := b.DeleteBucket(chatKey(12)); err != nil {
			return err
		}
		return b.Put(chatKey(12), []byte("incompatible legacy record"))
	}); err != nil {
		t.Fatal(err)
	}
	state.Volume = 90
	if err := s.PutRoomAndQueue(state); err == nil {
		t.Fatal("expected queue write to fail")
	}
	old, ok, err := s.GetRoom(12)
	if err != nil || !ok || old.Volume != 25 {
		t.Fatal(old.Volume, ok, err)
	}
}
