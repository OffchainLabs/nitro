// Copyright 2024-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::{
    collections::HashMap,
    fs::File,
    io::BufReader,
    path::{Path, PathBuf},
    sync::Arc,
};

use arbutil::{Bytes32, PreimageType};
use validation::ValidationRequest;

use crate::{
    machine::{GlobalState, Machine, ParentChainInput, argument_data_to_inbox},
    utils::CBytes,
};

pub fn prepare_machine(preimages: PathBuf, machines: PathBuf) -> eyre::Result<Machine> {
    let file = File::open(preimages)?;
    let reader = BufReader::new(file);

    let data = ValidationRequest::from_reader(reader)?;
    let preimages = data
        .preimages
        .into_iter()
        .flat_map(|preimage| preimage.1.into_iter())
        .collect::<HashMap<Bytes32, Vec<u8>>>();
    let preimage_resolver = move |_: u64, _: PreimageType, hash: Bytes32| -> Option<CBytes> {
        preimages
            .get(&hash)
            .map(|data| CBytes::from(data.as_slice()))
    };
    let preimage_resolver = Arc::new(Box::new(preimage_resolver));

    let binary_path = Path::new(&machines);
    let mut mach = Machine::new_from_wavm(binary_path)?;

    let block_hash: [u8; 32] = data.start_state.block_hash.0;
    let block_hash: Bytes32 = block_hash.into();
    let send_root: [u8; 32] = data.start_state.send_root.0;
    let send_root: Bytes32 = send_root.into();
    // This tool is only used to benchmark bold proving of block execution,
    // so the final two MEL fields are left as default.
    let bytes32_vals: [Bytes32; 4] = [
        block_hash,
        send_root,
        Bytes32::default(),
        Bytes32::default(),
    ];
    let u64_vals: [u64; 2] = [data.start_state.batch, data.start_state.pos_in_batch];
    let start_state = GlobalState {
        bytes32_vals,
        u64_vals,
    };

    for (arch, wasm) in data.user_wasms.iter() {
        if arch != "wavm" {
            continue;
        }
        for (id, wasm) in wasm.iter() {
            mach.add_stylus_module(*id, wasm.as_vec());
        }
    }

    mach.set_global_state(start_state);

    let mut mel_config_address = Bytes32::default();
    mel_config_address.0[12..].copy_from_slice(&data.mel_config_address.0);
    mach.set_parent_chain_input(ParentChainInput::TargetBlockHash, data.target_block_hash);
    mach.set_parent_chain_input(ParentChainInput::MelConfigAddress, mel_config_address);

    mach.set_preimage_resolver(preimage_resolver);

    let identifier = argument_data_to_inbox(0).unwrap();
    for batch_info in data.batch_info.iter() {
        mach.add_inbox_msg(identifier, batch_info.number, batch_info.data.clone());
    }

    let identifier = argument_data_to_inbox(1).unwrap();
    mach.add_inbox_msg(identifier, data.delayed_msg_nr, data.delayed_msg);

    Ok(mach)
}
