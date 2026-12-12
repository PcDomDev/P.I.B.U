# Third-party components

P.I.B.U. itself is under the [MIT License](LICENSE). It uses the following components under their own licences.

| Component | Used for | Licence |
|---|---|---|
| [Nunito](https://github.com/googlefonts/nunito) (subset in `ui/nunito.woff2`) | Interface font | SIL Open Font License 1.1 — [text](third_party/licenses/Nunito-OFL.txt) |
| [go-webview2](https://github.com/jchv/go-webview2) (patched copy in `third_party/go-webview2`) | Windows window | MIT — [text](third_party/go-webview2/LICENSE) |
| [go-winloader](https://github.com/jchv/go-winloader) | Used by go-webview2 | ISC |
| [quic-go](https://github.com/quic-go/quic-go) | Internet mode transport | MIT |
| [schollz/pake](https://github.com/schollz/pake) | Password-authenticated key exchange | MIT |
| [siec](https://github.com/tscholl2/siec) | Curve used by pake | MIT |
| [filippo.io/edwards25519](https://github.com/FiloSottile/edwards25519) | Used by pake | BSD-3-Clause |
| [skip2/go-qrcode](https://github.com/skip2/go-qrcode) | QR code for the Wi-Fi network | MIT |
| [golang.org/x/*](https://pkg.go.dev/golang.org/x) | Go extended libraries (via quic-go) | BSD-3-Clause |
| [Gradle wrapper](https://github.com/gradle/gradle) (`android/gradlew`, `android/gradle/wrapper`) | Android build | Apache-2.0 |
| AndroidX libraries | Android app | Apache-2.0 |

Public services used at run time for finding peers (internet mode only): STUN servers of Google and Cloudflare, and the [ntfy.sh](https://ntfy.sh) mailbox. Only encrypted addresses pass through them.
