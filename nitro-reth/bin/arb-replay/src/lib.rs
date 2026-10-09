// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Fixtures shared between the replay guest binary and its runner test.

pub mod arbcrypto;
// TEMPORARY (NIT-5968): delete once the real MEL0 driver lands.
pub mod exit_early;
pub mod programs;
pub mod wavm_inbox;
pub mod wavmio;
