package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type testRecoverySubject int

func (s testRecoverySubject) String() string { return fmt.Sprint(int(s)) }

// etcd accepts connections but never answers, so every attempt takes the whole
// request timeout.
func TestShutdownDuringStorageOutageIsBounded(t *testing.T) {
	listener := testListener(t)
	components := shutdownEtcdComponents(t, "127.0.0.1:1", "http://"+listener.Addr().String(), t.Name())
	for i := range 100 {
		components.StorageRecovery().Retry(testRecoverySubject(i), func() error {
			_, err := components.LockerStorage().CompareAndSwap(fmt.Sprint(i), "locked:token", "unlocked")
			return err
		})
	}
	time.Sleep(time.Second)
	started := time.Now()
	components.Close()
	require.Less(t, time.Since(started), 8*time.Second)
}
