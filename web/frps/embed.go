//go:build !noweb

package frps

import (
	"embed"

	"github.com/SianHH/frp-package/assets"
)

//go:embed dist
var EmbedFS embed.FS

func init() {
	assets.Register(EmbedFS)
}
