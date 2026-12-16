// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
//! The one error opening and reading a [`ParentChainState`](crate::ParentChainState) returns.

use alloy_primitives::{Address, B256};
use arb_chain_state::StorageReadError;

/// The preimages, or the MEL config they hold, do not settle a read.
#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub enum ReadError {
    /// A proof is incomplete or malformed: the walk could not settle a value.
    #[error(transparent)]
    Storage(#[from] StorageReadError),

    /// No account at the config address: the state proves it absent.
    #[error("no MEL config contract at {config} under state root {state_root}")]
    ConfigAbsent { config: Address, state_root: B256 },

    /// The Bridge slot is proven zero, which a configured chain never has.
    #[error("MEL config {config} holds an empty Bridge address")]
    BridgeAddressIsEmpty { config: Address },

    /// The Bridge slot holds a word wider than an address.
    #[error("MEL config {config} Bridge slot holds {word}, which is not an address")]
    NotAnAddress { config: Address, word: B256 },

    /// The address the config names has no account, or one with no code. Its
    /// accumulators would read as exclusion-proven zeros: an empty inbox.
    #[error("MEL config {config} names Bridge {bridge}, which holds no contract")]
    BridgeNotAContract { config: Address, bridge: Address },
}
