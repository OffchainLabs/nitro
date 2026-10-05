// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

#![cfg(feature = "native")]

use std::{
    convert::TryInto,
    fs::File,
    io::{BufReader, BufWriter, ErrorKind, Read, Write},
    path::{Path, PathBuf},
    sync::Arc,
};

use arbutil::{Bytes32, Color, DebugColor, PreimageType, format};
use clap::Parser;
use eyre::{Context, Result, eyre};
use fnv::{FnvHashMap as HashMap, FnvHashSet as HashSet};
use prover::{
    machine::{
        GlobalState, InboxIdentifier, Machine, MachineStatus, ParentChainInput, PreimageResolver,
        ProofInfo,
    },
    prepare::prepare_machine,
    utils::{CBytes, file_bytes, hash_preimage},
    wavm::Opcode,
};
use serde::Deserialize;
use validation::GoGlobalState;

#[derive(Parser)]
#[command(name = "arbitrator-prover")]
struct Opts {
    binary: PathBuf,
    #[arg(short, long)]
    libraries: Vec<PathBuf>,
    #[arg(short, long)]
    output: Option<PathBuf>,
    #[arg(short = 'b', long)]
    proving_backoff: bool,
    #[arg(long)]
    allow_hostapi: bool,
    #[arg(long)]
    inbox_add_stub_headers: bool,
    #[arg(long)]
    debug_funcs: bool,
    #[arg(long)]
    /// print modules to the console
    print_modules: bool,
    #[arg(long)]
    /// print wasm module root to the console
    print_wasmmoduleroot: bool,
    /// profile output instead of generting proofs
    #[arg(short = 'p', long)]
    profile_run: bool,
    /// simple summary of hot opcodes
    #[arg(long)]
    profile_sum_opcodes: bool,
    /// simple summary of hot functions
    #[arg(long)]
    profile_sum_funcs: bool,
    /// profile written in "folded" format (use as input for e.g. inferno-flamegraph)
    #[arg(long)]
    profile_output: Option<PathBuf>,
    #[arg(short = 'i', long, default_value = "1")]
    proving_interval: u64,
    #[arg(short = 's', long, default_value = "0")]
    proving_start: u64,
    #[arg(long, default_value = "0")]
    delayed_inbox_position: u64,
    #[arg(long, default_value = "0")]
    inbox_position: u64,
    #[arg(long, default_value = "0")]
    position_within_message: u64,
    #[arg(long)]
    last_block_hash: Option<String>,
    #[arg(long)]
    last_send_root: Option<String>,
    #[arg(long)]
    mel_state_root: Option<String>,
    #[arg(long)]
    mel_msg_hash: Option<String>,
    /// Target block hash served through `GetParentChainInput` (MEL), 32-byte hex.
    #[arg(long)]
    target_block_hash: Option<String>,
    /// MEL config address served through `GetParentChainInput`, 20-byte hex.
    #[arg(long)]
    mel_config_address: Option<String>,
    #[arg(long)]
    inbox: Vec<PathBuf>,
    #[arg(long)]
    delayed_inbox: Vec<PathBuf>,
    #[arg(long)]
    preimages: Option<PathBuf>,
    #[arg(long)]
    stylus_modules: Vec<PathBuf>,
    /// Require that the machine end in the Finished state
    #[arg(long)]
    require_success: bool,
    /// Generate WAVM binary, until host io state, and module root and exit
    #[arg(long)]
    generate_binaries: Option<PathBuf>,
    #[arg(long)]
    skip_until_host_io: bool,
    #[arg(long)]
    max_steps: Option<u64>,
    /// Options for WAVM binary generation.
    #[arg(long, default_value = "module-root.txt")]
    module_root_filename: String,
    #[arg(long, default_value = "machine.v2.wavm.br")]
    brotli_wavm_machine_filename: String,
    #[arg(long, default_value = "until-host-io-state.bin")]
    until_hostio_bin_filename: String,
    // JSON inputs supercede any of the command-line inputs which could
    // be specified in the JSON file.
    #[arg(long)]
    json_inputs: Option<PathBuf>,
    /// Count WAVM steps to completion and print the result, then exit.
    /// Much faster than proof generation or --profile-run.
    #[arg(long)]
    count_steps: bool,
}

fn file_with_stub_header(path: &Path, headerlength: usize) -> Result<Vec<u8>> {
    let mut msg = vec![0u8; headerlength];
    File::open(path).unwrap().read_to_end(&mut msg)?;
    Ok(msg)
}

fn decode_hex_arg(arg: &Option<String>, name: &str) -> Result<Bytes32> {
    if let Some(arg) = arg {
        let mut arg = arg.as_str();
        if arg.starts_with("0x") {
            arg = &arg[2..];
        }
        let mut bytes32 = Bytes32::default();
        hex::decode_to_slice(arg, &mut bytes32.0)
            .wrap_err_with(|| format!("failed to parse {name} contents"))?;
        Ok(bytes32)
    } else {
        Ok(Bytes32::default())
    }
}

/// Decodes a 20-byte hex address, left-padded to 32 bytes.
fn decode_address_arg(arg: &Option<String>, name: &str) -> Result<Bytes32> {
    let Some(arg) = arg else {
        return Ok(Bytes32::default());
    };
    let bytes = hex::decode(arg.trim_start_matches("0x"))
        .wrap_err_with(|| format!("failed to parse {name} contents"))?;
    if bytes.len() != 20 {
        return Err(eyre!("{name} must be 20 bytes, got {}", bytes.len()));
    }
    let mut bytes32 = Bytes32::default();
    bytes32.0[12..].copy_from_slice(&bytes);
    Ok(bytes32)
}

#[derive(Debug, Default, Copy, Clone, PartialEq, Eq)]
struct SimpleProfile {
    count: u64,
    total_cycles: u64,
    local_cycles: u64,
}

const INBOX_HEADER_LEN: usize = 40; // also in test-case's host-io.rs & contracts's OneStepProverHostIo.sol
const DELAYED_HEADER_LEN: usize = 112; // also in test-case's host-io.rs & contracts's OneStepProverHostIo.sol

#[cfg(feature = "native")]
fn main() -> Result<()> {
    let opts = Opts::parse();
    let expected_state = get_expected_state(&opts)?;

    if opts.print_wasmmoduleroot {
        match Machine::new_from_wavm(&opts.binary) {
            Ok(mach) => {
                println!("{}", mach.get_modules_root());
                return Ok(());
            }
            Err(err) => {
                eprintln!("Error loading binary: {err}");
                return Err(err);
            }
        }
    }

    let mut mach = initialize_machine(&opts)?;

    // Neither input is part of the machine hash; one left unset stays ABSENT, as under the Go host.
    if opts.target_block_hash.is_some() {
        mach.set_parent_chain_input(
            ParentChainInput::TargetBlockHash,
            decode_hex_arg(&opts.target_block_hash, "--target-block-hash")?,
        );
    }
    if opts.mel_config_address.is_some() {
        mach.set_parent_chain_input(
            ParentChainInput::MelConfigAddress,
            decode_address_arg(&opts.mel_config_address, "--mel-config-address")?,
        );
    }

    for path in &opts.stylus_modules {
        let err = || eyre!("failed to read module at {}", path.to_string_lossy().red());
        let wasm = file_bytes(path).wrap_err_with(err)?;
        let codehash = &Bytes32::default();
        mach.add_program(&wasm, codehash, 1, true)
            .wrap_err_with(err)?;
    }

    if opts.count_steps {
        let start = std::time::Instant::now();
        while !mach.is_halted() {
            mach.step_n(1 << 20)?;
        }
        if opts.require_success && mach.get_status() != MachineStatus::Finished {
            eprintln!("Machine didn't finish: {}", mach.get_status().red());
            std::process::exit(1);
        }
        println!(
            "WAVM steps: {}, time: {:.3}s",
            mach.get_steps(),
            start.elapsed().as_secs_f64(),
        );
        return Ok(());
    }

    if opts.print_modules {
        mach.print_modules();
    }

    if let Some(output_path) = opts.generate_binaries {
        let mut module_root_file = File::create(output_path.join(opts.module_root_filename))?;
        writeln!(module_root_file, "{}", mach.get_modules_root())?;
        module_root_file.flush()?;

        mach.serialize_binary(output_path.join(opts.brotli_wavm_machine_filename))?;
        while !mach.next_instruction_is_host_io() {
            mach.step_n(1)?;
        }
        mach.serialize_state(output_path.join(opts.until_hostio_bin_filename))?;

        return Ok(());
    }

    println!("Starting machine hash: {}", mach.hash());

    let mut proofs: Vec<ProofInfo> = Vec::new();
    let mut seen_states = HashSet::default();
    let mut proving_backoff: HashMap<(Opcode, u64), usize> = HashMap::default();
    let mut opcode_profile: HashMap<Opcode, SimpleProfile> = HashMap::default();
    let mut func_profile: HashMap<(usize, usize), SimpleProfile> = HashMap::default();
    let mut func_stack: Vec<(usize, usize, SimpleProfile)> = Vec::default();
    let mut backtrace_stack: Vec<(usize, usize)> = Vec::default();
    let mut cycles_measured_total: u64 = 0;
    let mut profile_backtrace_counts: HashMap<Vec<(usize, usize)>, u64> = HashMap::default();
    let cycles_bigloop_start: u64;
    let cycles_bigloop_end: u64;
    #[cfg(target_arch = "x86_64")]
    unsafe {
        cycles_bigloop_start = core::arch::x86_64::_rdtsc();
    }
    mach.step_n(opts.proving_start)?;
    if opts.skip_until_host_io && !opts.profile_run {
        while !mach.next_instruction_is_host_io() {
            mach.step_n(1)?;
        }
    }
    let mut skipping_profiling = opts.skip_until_host_io;
    while !mach.is_halted() {
        if let Some(max_steps) = opts.max_steps
            && mach.get_steps() >= max_steps
        {
            break;
        }

        let next_inst = mach.get_next_instruction().unwrap();
        let next_opcode = next_inst.opcode;

        if opts.proving_backoff {
            let mut extra_data = 0;
            if matches!(
                next_opcode,
                Opcode::ReadInboxMessage | Opcode::ReadPreImage | Opcode::SwitchThread
            ) {
                extra_data = next_inst.argument_data;
            }
            let count_entry = proving_backoff
                .entry((next_opcode, extra_data))
                .or_insert(0);
            *count_entry += 1;
            let count = *count_entry;
            // Apply an exponential backoff to how often to prove an instruction;
            let prove = count < 5
                || (count < 25 && count.is_multiple_of(5))
                || (count < 125 && count.is_multiple_of(25));
            if !prove {
                mach.step_n(1)?;
                continue;
            }
        }

        if opts.profile_run {
            skipping_profiling = skipping_profiling && !mach.next_instruction_is_host_io();
            let start: u64;
            let end: u64;
            let pc = mach.get_pc().unwrap();
            #[cfg(target_arch = "x86_64")]
            unsafe {
                start = core::arch::x86_64::_rdtsc();
            }
            mach.step_n(1)?;
            #[cfg(target_arch = "x86_64")]
            unsafe {
                end = core::arch::x86_64::_rdtsc();
            }
            #[cfg(not(target_arch = "x86_64"))]
            {
                start = 0;
                end = 1;
            }
            let profile_time = end - start;

            if !skipping_profiling {
                cycles_measured_total += profile_time;
            }

            if opts.profile_sum_opcodes && !skipping_profiling {
                let opprofile = opcode_profile.entry(next_opcode).or_default();
                opprofile.count += 1;
                opprofile.total_cycles += profile_time;
            }

            if pc.inst == 0 {
                func_stack.push((pc.module(), pc.func(), SimpleProfile::default()));
                backtrace_stack.push((pc.module(), pc.func()));
            }
            let this_func_profile = &mut func_stack.last_mut().unwrap().2;
            if !skipping_profiling {
                this_func_profile.count += 1;
                this_func_profile.total_cycles += profile_time;
                this_func_profile.local_cycles += profile_time;
            }
            if next_opcode == Opcode::Return {
                let (module, func, profile) = func_stack.pop().unwrap();

                if opts.profile_sum_funcs && !skipping_profiling {
                    if let Some(parent_func) = &mut func_stack.last_mut() {
                        parent_func.2.count += profile.count;
                        parent_func.2.total_cycles += profile.total_cycles;
                    }
                    let func_profile_entry = func_profile.entry((module, func)).or_default();
                    func_profile_entry.count += profile.count;
                    func_profile_entry.total_cycles += profile.total_cycles;
                    func_profile_entry.local_cycles += profile.local_cycles;
                }

                if opts.profile_output.is_some() && !skipping_profiling {
                    *profile_backtrace_counts
                        .entry(backtrace_stack.clone())
                        .or_default() += profile.local_cycles;
                }
                backtrace_stack.pop();
            }
        } else {
            let values = mach.get_data_stack();
            let inters = mach.get_internals_stack();
            if !values.is_empty() {
                println!("{} {}", "Machine stack".grey(), format::commas(values));
            }
            if !inters.is_empty() {
                println!("{} {}", "Internals    ".grey(), format::commas(inters));
            }
            print!(
                "Generating proof {} (inst {}) for {}{}",
                proofs.len().blue(),
                mach.get_steps().blue(),
                next_opcode.debug_mint(),
                match next_inst.argument_data {
                    0 => "".into(),
                    v => format!(" with data 0x{v:x}"),
                }
            );
            std::io::stdout().flush().unwrap();
            let before = mach.hash();
            if !seen_states.insert(before) {
                break;
            }
            let proof = mach.serialize_proof();
            mach.step_n(1)?;
            let after = mach.hash();
            println!(" - done");
            proofs.push(ProofInfo {
                before: hex::encode(before),
                proof: hex::encode(proof),
                after: hex::encode(after),
            });
            mach.step_n(opts.proving_interval.saturating_sub(1))?;
        }
    }
    #[cfg(target_arch = "x86_64")]
    unsafe {
        cycles_bigloop_end = core::arch::x86_64::_rdtsc();
    }
    #[cfg(not(target_arch = "x86_64"))]
    {
        cycles_bigloop_start = 0;
        cycles_bigloop_end = 0;
    }

    let cycles_bigloop = cycles_bigloop_end - cycles_bigloop_start;

    if !proofs.is_empty() && mach.is_halted() {
        let hash = mach.hash();
        proofs.push(ProofInfo {
            before: hex::encode(hash),
            proof: hex::encode(mach.serialize_proof()),
            after: hex::encode(hash),
        });
    }

    println!(
        "End GlobalState:\n  BlockHash: {:?}\n  SendRoot: {:?}\n  Batch: {}\n  PosInBatch: {}",
        mach.get_global_state().bytes32_vals[0],
        mach.get_global_state().bytes32_vals[1],
        mach.get_global_state().u64_vals[0],
        mach.get_global_state().u64_vals[1]
    );
    println!("End machine status: {:?}", mach.get_status());
    println!("End machine hash: {}", mach.hash());
    println!("End machine stack: {:?}", mach.get_data_stack());
    println!("End machine backtrace:");
    mach.print_backtrace(false);

    if let Some(out) = opts.output {
        let out = File::create(out)?;
        serde_json::to_writer_pretty(out, &proofs)?;
    }

    if opts.profile_run {
        let mut sum = SimpleProfile::default();
        while let Some((module, func, profile)) = func_stack.pop() {
            sum.total_cycles += profile.total_cycles;
            sum.count += profile.count;
            let entry = func_profile.entry((module, func)).or_default();
            entry.count += sum.count;
            entry.total_cycles += sum.total_cycles;
            entry.local_cycles += profile.local_cycles;
        }

        println!(
            "Total cycles measured {} out of {} in loop ({}%)",
            cycles_measured_total,
            cycles_bigloop,
            (cycles_measured_total as f64) * 100.0 / (cycles_bigloop as f64)
        );

        if opts.profile_sum_opcodes {
            println!("\n===Operations:");
            let mut ops_vector: Vec<_> = opcode_profile.iter().collect();
            ops_vector.sort_by(|a, b| b.1.total_cycles.cmp(&a.1.total_cycles));
            let mut printed = 0;
            for (opcode, profile) in ops_vector {
                println!(
                    "Opcode {:?}: steps: {} cycles: {} ({}%)",
                    opcode,
                    profile.count,
                    profile.total_cycles,
                    (profile.total_cycles as f64) * 100.0 / (cycles_measured_total as f64),
                );
                printed += 1;
                if printed > 20 {
                    break;
                }
            }
        }
        let format_pc = |module_num: usize, func_num: usize| -> (String, String) {
            let Some(names) = mach.get_module_names(module_num) else {
                return (
                    format!("[unknown {module_num}]"),
                    format!("[unknown {func_num}]"),
                );
            };
            let module_name = names.module.clone();
            let func_idx = func_num as u32;
            let mut name = names
                .functions
                .get(&func_idx)
                .cloned()
                .unwrap_or_else(|| format!("[unknown {func_idx}]"));
            name = rustc_demangle::demangle(&name).to_string();
            (module_name, name)
        };

        if opts.profile_sum_funcs {
            println!("\n===Functions:");
            let mut func_vector: Vec<_> = func_profile.iter().collect();
            func_vector.sort_by(|a, b| b.1.total_cycles.cmp(&a.1.total_cycles));
            let mut printed = 0;
            for (&(module_num, func), profile) in func_vector {
                let (module_name, name) = format_pc(module_num, func);
                let percent =
                    (profile.total_cycles as f64) * 100.0 / (cycles_measured_total as f64);
                println!(
                    "module {}: function: {} {} steps: {} cycles: {} ({}%)",
                    module_name, func, name, profile.count, profile.total_cycles, percent,
                );
                printed += 1;
                if printed > 20 && percent < 3.0 {
                    break;
                }
            }
        }

        if let Some(out) = opts.profile_output {
            let mut out = BufWriter::new(File::create(out)?);
            for (backtrace, count) in profile_backtrace_counts {
                let mut path = String::new();
                let mut last_module = None;
                for (module, func) in backtrace {
                    let (module_name, func_name) = format_pc(module, func);
                    if last_module != Some(module) {
                        path += "[module] ";
                        path += &module_name;
                        path += ";";
                        last_module = Some(module);
                    }
                    path += &func_name;
                    path += ";";
                }
                path.pop(); // remove trailing ';'
                writeln!(out, "{path} {count}")?;
            }
            out.flush()?;
        }
    }

    if opts.require_success && mach.get_status() != MachineStatus::Finished {
        eprintln!("Machine didn't finish: {}", mach.get_status().red());
        std::process::exit(1);
    }

    if let Some(expected) = expected_state {
        if mach.get_status() != MachineStatus::Finished {
            eprintln!("Machine did not finish: {}", mach.get_status().red());
            std::process::exit(1);
        }
        let actual = mach.get_global_state().into();
        if expected != actual {
            eprintln!("Expected state does not match actual state: {expected:?} != {actual:?}");
            std::process::exit(1);
        } else {
            println!("Computed state matches the expected one");
        }
    }

    Ok(())
}

fn get_expected_state(opts: &Opts) -> Result<Option<GoGlobalState>> {
    let Some(ref path) = opts.json_inputs else {
        return Ok(None);
    };

    #[derive(Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct ExpectedState {
        #[serde(default)]
        expected_end_state: Option<GoGlobalState>,
    }

    let file = File::open(path)?;
    Ok(serde_json::from_reader::<_, ExpectedState>(BufReader::new(file))?.expected_end_state)
}

fn initialize_machine(opts: &Opts) -> eyre::Result<Machine> {
    if let Some(json_inputs) = opts.json_inputs.clone() {
        prepare_machine(json_inputs, opts.binary.clone())
    } else {
        let mut inbox_contents = HashMap::default();
        let mut inbox_position = opts.inbox_position;
        let mut delayed_position = opts.delayed_inbox_position;
        let inbox_header_len;
        let delayed_header_len;
        if opts.inbox_add_stub_headers {
            inbox_header_len = INBOX_HEADER_LEN;
            delayed_header_len = DELAYED_HEADER_LEN + 1;
        } else {
            inbox_header_len = 0;
            delayed_header_len = 0;
        }

        for path in opts.inbox.clone() {
            inbox_contents.insert(
                (InboxIdentifier::Sequencer, inbox_position),
                file_with_stub_header(&path, inbox_header_len)?,
            );
            println!("read file {:?} to seq. inbox {}", &path, inbox_position);
            inbox_position += 1;
        }
        for path in opts.delayed_inbox.clone() {
            inbox_contents.insert(
                (InboxIdentifier::Delayed, delayed_position),
                file_with_stub_header(&path, delayed_header_len)?,
            );
            delayed_position += 1;
        }

        let mut preimages: HashMap<PreimageType, HashMap<Bytes32, CBytes>> = HashMap::default();
        if let Some(path) = opts.preimages.clone() {
            let mut file = BufReader::new(File::open(path)?);
            loop {
                let mut ty_buf = [0u8; 1];
                match file.read_exact(&mut ty_buf) {
                    Ok(()) => {}
                    Err(e) if e.kind() == ErrorKind::UnexpectedEof => break,
                    Err(e) => return Err(e.into()),
                }
                let preimage_ty: PreimageType = ty_buf[0].try_into()?;

                let mut size_buf = [0u8; 8];
                file.read_exact(&mut size_buf)?;
                let size = u64::from_le_bytes(size_buf) as usize;
                let mut buf = vec![0u8; size];
                file.read_exact(&mut buf)?;

                let hash = hash_preimage(&buf, preimage_ty)?;
                preimages
                    .entry(preimage_ty)
                    .or_default()
                    .insert(hash.into(), buf.as_slice().into());
            }
        }
        let preimage_resolver =
            Arc::new(move |_, ty, hash| preimages.get(&ty).and_then(|m| m.get(&hash)).cloned())
                as PreimageResolver;

        let last_block_hash = decode_hex_arg(&opts.last_block_hash, "--last-block-hash")?;
        let last_send_root = decode_hex_arg(&opts.last_send_root, "--last-send-root")?;
        let mel_state_root = decode_hex_arg(&opts.mel_state_root, "--mel-state-root")?;
        let mel_msg_hash = decode_hex_arg(&opts.mel_msg_hash, "--mel-msg-hash")?;

        let global_state = GlobalState {
            u64_vals: [opts.inbox_position, opts.position_within_message],
            bytes32_vals: [
                last_block_hash,
                last_send_root,
                mel_state_root,
                mel_msg_hash,
            ],
        };

        Machine::from_paths(
            &opts.libraries,
            &opts.binary,
            true,
            opts.allow_hostapi,
            opts.debug_funcs,
            true,
            global_state,
            inbox_contents,
            preimage_resolver,
        )
    }
}
