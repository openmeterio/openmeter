# @openmeter/typespec-rust

A TypeSpec emitter that writes the generated part of the OpenMeter Rust SDK, the crate in [`api/v3/client-rust`](../../../v3/client-rust).

## Output

The emitter writes `src/models`, `src/resources` and `src/blocking/resources.rs`, formats them with `rustfmt`, and deletes files in the two directories that it no longer writes. The rest of the crate, its tests, `Cargo.toml` and README are written by hand and use the generated code. Never edit a generated file. Change the emitter and regenerate.

`rustfmt` has to be on the PATH, in the version that `api/v3/client-rust/rust-toolchain.toml` pins. The Nix shell has it, and rustup picks it by itself once the toolchain is installed.

## How it works

`renderCrate` in `src/emitter.tsx` returns every file as text, before `rustfmt`. The tests call it with small TypeSpec programs.

| File               | Job                                                                              |
| ------------------ | -------------------------------------------------------------------------------- |
| `src/plan.ts`      | Which services, types and parameters there are, and the module each type goes in |
| `src/reach.ts`     | Which types a request or a response contains                                     |
| `src/types.ts`     | The Rust name and shape of a TypeSpec type                                       |
| `src/fields.ts`    | The Rust type, serde attributes, default and description of a property           |
| `src/methods.ts`   | The async methods of a service and their blocking versions                       |
| `src/components/*` | The Alloy components for structs, enums, unions and services                     |

Operations get their service and method name from [`typespec-sdk-common`](../typespec-sdk-common), which the Go emitter uses too. Operations with `x-internal` or `x-private` go under `client.internal()`.

The emitter stops with an error where the API uses something the crate has no code for: a query style that `src/query.rs` does not write, an encoding without a Rust type, a union whose members nothing tells apart, a model with properties it does not list, a number in a list that could be NaN, a required field that only the requests or only the responses of a shared model have, or two types with one Rust name. Add support for it, or change the API definition.

## Options

They are declared in `src/lib.ts` and set in [`packages/aip/tspconfig.yaml`](../aip/tspconfig.yaml).

| Option                | Purpose                                                                                                                                         |
| --------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| `include-services`    | The service namespaces to write. All when omitted.                                                                                              |
| `strip-name-prefixes` | Prefixes to drop from type names. A short name that another type has is an error.                                                               |
| `secret-properties`   | Properties to leave out of `Debug` output besides the `@secret` ones, as a wire name or `Type.name`. An entry that matches nothing is an error. |

When you add a property that holds a credential, mark it with `@secret` or list it in `secret-properties`. The emitter cannot tell by itself. An entry without a type stays valid as long as one property has that name, so a rename of only one of them goes unnoticed.

## Commands

| Task                | Command                                      |
| ------------------- | -------------------------------------------- |
| Build all emitters  | `pnpm run build`, in `api/spec`              |
| Check the emitter   | `pnpm check` (typecheck and tests)           |
| Regenerate the SDK  | `make gen-api`, in the repository root       |
| Check the generated | `make test-rust-sdk`, in the repository root |
