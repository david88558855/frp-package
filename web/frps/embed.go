//go:build !noweb

package frps

import (
	"embed"

	"github.com/david88558855/frp-package/assets"
)

//go:embed dist
var EmbedFS embed.FS

func init() {
	assets.Register(EmbedFS)
}
