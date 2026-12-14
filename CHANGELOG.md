# Changelog

## [0.5.5](https://github.com/NRngnl/wireproxy-gui/compare/v0.5.4...v0.5.5) (2026-12-14)


### Miscellaneous Chores

* **release:** trigger 0.5.5 release ([#54](https://github.com/NRngnl/wireproxy-gui/issues/54)) ([78f8551](https://github.com/NRngnl/wireproxy-gui/commit/78f8551e78f21b99ed1751ee23070c9d2aa2da2f))

## [0.5.4](https://github.com/NRngnl/wireproxy-gui/compare/v0.5.3...v0.5.4) (2026-12-14)


### Performance Improvements

* **net:** optimize tailscale, socks5, forward, and dns paths ([#48](https://github.com/NRngnl/wireproxy-gui/issues/48)) ([3ece8c7](https://github.com/NRngnl/wireproxy-gui/commit/3ece8c7228a8cd682ae9ddf647291a31aafcf53c))
* **wireguard:** add 128-batch tun, fast udp bind, and socks5 connect relay ([#51](https://github.com/NRngnl/wireproxy-gui/issues/51)) ([8cfcc5e](https://github.com/NRngnl/wireproxy-gui/commit/8cfcc5ecbe6900886a9e62c678882ad5ee1d772f))

## [0.5.3](https://github.com/NRngnl/wireproxy-gui/compare/v0.5.2...v0.5.3) (2026-12-14)


### Miscellaneous Chores

* **release:** release 0.5.3 ([#46](https://github.com/NRngnl/wireproxy-gui/issues/46)) ([abd0e7f](https://github.com/NRngnl/wireproxy-gui/commit/abd0e7f6b918a208dc4df1098c623ec9ca5a8208))

## [0.5.2](https://github.com/NRngnl/wireproxy-gui/compare/v0.5.1...v0.5.2) (2026-12-07)


### Miscellaneous Chores

* **release:** release 0.5.2 ([#42](https://github.com/NRngnl/wireproxy-gui/issues/42)) ([6ec4325](https://github.com/NRngnl/wireproxy-gui/commit/6ec4325477994d2da4e7f203cbddc8b7f2007b47))

## [0.5.1](https://github.com/NRngnl/wireproxy-gui/compare/v0.5.0...v0.5.1) (2026-11-24)


### Bug Fixes

* **tailscale:** track live peer relay and direct forward paths ([#38](https://github.com/NRngnl/wireproxy-gui/issues/38)) ([4f121e0](https://github.com/NRngnl/wireproxy-gui/commit/4f121e04e72b6e7049ddf8c4df16ecea669c0f95))

## [0.5.0](https://github.com/NRngnl/wireproxy-gui/compare/v0.4.2...v0.5.0) (2026-11-19)


### Features

* **forward:** add local port forwards through the embedded backend ([#35](https://github.com/NRngnl/wireproxy-gui/issues/35)) ([14403be](https://github.com/NRngnl/wireproxy-gui/commit/14403be6a433a0a55cf586baeded9f3ddb2e4304))

## [0.4.2](https://github.com/NRngnl/wireproxy-gui/compare/v0.4.1...v0.4.2) (2026-11-18)


### Bug Fixes

* **tailscale:** wait for peers before applying a saved exit node ([#33](https://github.com/NRngnl/wireproxy-gui/issues/33)) ([f363478](https://github.com/NRngnl/wireproxy-gui/commit/f36347880ffad249d9ba7ad10ecd461dfae4e7e0))

## [0.4.1](https://github.com/NRngnl/wireproxy-gui/compare/v0.4.0...v0.4.1) (2026-11-18)


### Bug Fixes

* **socks5:** bound relay lifetimes and report udp failures ([#31](https://github.com/NRngnl/wireproxy-gui/issues/31)) ([34597dd](https://github.com/NRngnl/wireproxy-gui/commit/34597ddba60b432f0390c796af6d6361b5e7389b))

## [0.4.0](https://github.com/NRngnl/wireproxy-gui/compare/v0.3.3...v0.4.0) (2026-11-10)


### Features

* **ui:** rebuild the desktop ui on lobe-mygo ([#26](https://github.com/NRngnl/wireproxy-gui/issues/26)) ([ac2347e](https://github.com/NRngnl/wireproxy-gui/commit/ac2347e7b8cacb8f925f2bba7308c7466246dd53))

## [0.3.3](https://github.com/NRngnl/wireproxy-gui/compare/v0.3.2...v0.3.3) (2026-11-07)


### Bug Fixes

* **ui:** use a monochrome template tray icon on macOS so it follows the menu bar appearance ([#21](https://github.com/NRngnl/wireproxy-gui/issues/21)) ([1668228](https://github.com/NRngnl/wireproxy-gui/commit/1668228fe72a7b2ce9b102f299ac10695d3a9532))

## [0.3.2](https://github.com/NRngnl/wireproxy-gui/compare/v0.3.1...v0.3.2) (2026-11-04)


### Bug Fixes

* **release:** build Linux natively and smoke-test every release artifact ([#19](https://github.com/NRngnl/wireproxy-gui/issues/19)) ([59996c7](https://github.com/NRngnl/wireproxy-gui/commit/59996c7b329e040ac45da930186d8d7ceecb9821))

## [0.3.1](https://github.com/NRngnl/wireproxy-gui/compare/v0.3.0...v0.3.1) (2026-11-04)


### Bug Fixes

* **release:** run release tests with the ci tag like CI ([#17](https://github.com/NRngnl/wireproxy-gui/issues/17)) ([8c355d8](https://github.com/NRngnl/wireproxy-gui/commit/8c355d8352de826993c0b04142cdd62b627a1c4d))

## [0.3.0](https://github.com/NRngnl/wireproxy-gui/compare/v0.2.4...v0.3.0) (2026-11-04)


### Features

* **ui:** add app icon and option to hide Dock icon when tray is available ([#14](https://github.com/NRngnl/wireproxy-gui/issues/14)) ([37a189a](https://github.com/NRngnl/wireproxy-gui/commit/37a189a1efeaf211636b490f4a657281c576265f))


### Bug Fixes

* **release:** tag releases as vX.Y.Z without component prefix ([#16](https://github.com/NRngnl/wireproxy-gui/issues/16)) ([809591e](https://github.com/NRngnl/wireproxy-gui/commit/809591ef42f842028e146fe7dc6bc64a058b26cc))
