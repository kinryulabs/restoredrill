package source

import (
	"strings"
	"testing"
)

func TestAzureSignatureIsNotRepeated(t *testing.T) {
	// restic prints the query in another order than AZURE_ACCOUNT_SAS has it.
	got := redact(`Fatal: unable to open config file: Head "https://acct.blob.core.windows.net/cont/x%2Fconfig?sig=MADEUP%2Fabc%3D&sp=rl&sv=2024-01-01": Bad Gateway`,
		[]string{"AZURE_ACCOUNT_SAS=sv=2024-01-01&sp=rl&sig=MADEUP%2Fabc%3D"})
	if strings.Contains(got, "MADEUP") || !strings.Contains(got, "Bad Gateway") {
		t.Error(got)
	}
}
