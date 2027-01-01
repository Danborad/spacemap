package db

import (
	"context"
	"fmt"
	"testing"
)

func TestHardlinkHistoryRestartAndPagination(t *testing.T) {
	dir := t.TempDir()
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var records []HardlinkRecord
	for n := 0; n < 22; n++ {
		records = append(records, HardlinkRecord{Source: "/share/保留 A", Target: fmt.Sprintf("/share/副本_%d", n)})
	}
	if err = d.QueueHardlinks("job", "/share", records); err != nil {
		t.Fatal(err)
	}
	for pos := 0; pos < 21; pos++ {
		if err = d.FinishHardlink("job", pos, "linked", "", 123); err != nil {
			t.Fatal(err)
		}
	}
	if err = d.Close(); err != nil {
		t.Fatal(err)
	}
	d, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	query := func(status, keyword string, page int) HardlinkPage {
		t.Helper()
		got, err := d.HardlinkHistory(context.Background(), "/share", status, keyword, page)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := query("", "", 1); got.Total != 22 || got.Pages != 2 || len(got.Items) != 20 || got.Items[0].Status != "interrupted" || got.Items[0].Reason == "" {
		t.Fatal(got)
	}
	if got := query("linked", "保留 a", 2); got.Total != 21 || len(got.Items) != 1 || got.Items[0].Target != "/share/副本_0" {
		t.Fatal(got)
	}
	if got := query("", "副本_2", 1); got.Total != 3 {
		t.Fatal(got)
	}
	if got := query("", "%", 1); got.Total != 0 {
		t.Fatal(got)
	}
}
