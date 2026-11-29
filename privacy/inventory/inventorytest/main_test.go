package inventorytest_test

import (
	"testing"

	"github.com/lowaa/go-server-kit/db/dbtest"
	"github.com/lowaa/go-server-kit/privacy/dsr/dsrtest"
)

func TestMain(m *testing.M) {
	dbtest.Main(m, dsrtest.Migrations())
}
