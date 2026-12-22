# demo: the devnet application

The devnet's application, and deliberately small: it boots
[`@op-cartesi/app`](../guest/ts) with the devnet genesis (`CHAIN_ID`, `OWNER` from
the image environment) and registers the one app-specific contract — a
counter at `0xc0de…01`, the smallest honest demonstration of the standard's
fall-through: an ABI, callbacks, and state that is simply a variable, because
application RAM belongs to the application (EVM-COMPAT §10a).

Everything standard lives in the workspace libraries:

- [`@op-cartesi/app`](../guest/ts) — the runtime: router, admission, the outcome
  model, the journaled ledger, the built-in handlers, and the application
  API (`app.contract({ address, abi, transactions, views })`).
- [`@op-cartesi/evm`](../lib/evm-compat/js) — the wire-level vocabulary:
  addresses, transaction parsing, `EvmCall`/`EvmSimulate`, `EvmLog`, report
  tags, and the built-in ABIs. Host tooling (devnet scripts, tests) imports
  from here.
- [`@op-cartesi/abis`](../lib/abi-drive/js) — the ABI drive
  ([docs/ABI-DRIVE-SPEC.md](../docs/ABI-DRIVE-SPEC.md)): the machine's own
  record of the contracts it serves. With the accounts drive
  ([docs/ACCOUNTS-DRIVE-SPEC.md](../docs/ACCOUNTS-DRIVE-SPEC.md)) naming the
  tokens, a stored snapshot describes its interface surface with no
  knowledge of the application.
- [`@op-cartesi/accounts`](../lib/accounts-drive/js) — the accounts drive itself.

## Build and run

```sh
bun install        # once, at the repo root (bun workspace)
bun run typecheck
bun run build      # esbuild bundle (dist/index.js)

cd .. && cartesi build   # @cartesi/cli 2.0 alpha → snapshot in .cartesi/image
```

The machine build is driven from the repo root, not from here:
[`cartesi.toml`](../cartesi.toml) lives there because the docker context has to
be the whole workspace anyway — which the CLI already defaults to, so the root
drive says only `dockerfile = "demo/Dockerfile"`, pointing back at this
directory.

The runtime's tests live with the runtime (`guest/ts`, `lib/abi-drive/js`):
`bun run test` at the repo root runs them all.

That `cartesi.toml` declares three drives: root, the accounts drive (raw, 1 MiB)
and the abi drive (raw, 256 KiB) — both unmounted, formatted by the
application at first boot before the first yield, and handed to the app user
with `user = "dapp"` (cartesi-init runs the entrypoint unprivileged). Their
sizes are powers of two so each is one aligned subtree of the machine's hash
tree, and because the guest formats them before that first yield, their headers
are inside the stored snapshot and the genesis state root covers them. The CLI
places them itself, where the spec recommends 2^55; the shim finds the drive by
its label through the machine config
([ACCOUNTS.md §5.1](../docs/ACCOUNTS.md)), so auto-placement is fine.

The kernel is whatever comes with the emulator that `cartesi build` runs. The
CLI prefers a `cartesi-machine` installed on the host and falls back to its sdk
image, which carries emulator 0.23.0 and Linux 6.18. The kernel is part of the
genesis state, so two hosts that should agree on genesis have to build with the
same one. A host emulator with no kernel at its default path needs
`ram_image = "<path>"` under `[machine]`.

Genesis parameters (`CHAIN_ID`, `OWNER`) are Dockerfile `ARG`s baked into the
image environment, which `cartesi build` passes into the machine — so they too
are covered by the genesis state root, and invisible from outside the snapshot.
The defaults match `devnet/lib/env.ts` (chain 901, anvil account 3). To
deviate, set `build_args` on `[drives.root]` *and* the matching variables for
the devnet, or the snapshot will disagree with the chain flags the engine runs
with.

`@cartesi/rollup` is not a dependency of this app: it belongs to
[`@op-cartesi/app`](../guest/ts), which is what actually drives the CMIO loop.
`stage.mts` still stages its native addon next to the bundle — esbuild cannot
inline a `.node` — but it finds it by following the dependency graph (this
app → the runtime → the addon), so the layout bun's isolated linker produces
is never assumed.

## Not here yet

The rest of EVM-COMPAT §11's shim half: `EvmLog` receipt decoding.
(Discovery is done — `eth_getCode` answers the `0xEFC751<kind>` markers so
wallets see routed addresses as contracts, and `cartesi_getContracts`
serves the full surface with ABIs; `bun scripts/contracts.ts` prints it.)
The CLI also auto-places flash drives — the shim discovers both drives by
label rather than assuming fixed starts.
