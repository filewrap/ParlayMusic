package store

import (
	"bytes"
	"go.etcd.io/bbolt"
	"testing"
)

func TestQuarantineMlPreservesOriginalRecord(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err = st.EnqueueMl("rejected-id", "ml.feedback", []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if err = st.QuarantineMl("rejected-id"); err != nil {
		t.Fatal(err)
	}
	if err = st.db.View(func(tx *bbolt.Tx) error {
		record := tx.Bucket([]byte("ml_outbox_rejected")).Get([]byte("rejected-id"))
		if !bytes.Contains(record, []byte(`"payload":{"a":1}`)) || tx.Bucket(bucketMlOutbox).Get([]byte("rejected-id")) != nil {
			t.Fatal("quarantine did not atomically move the original record")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
