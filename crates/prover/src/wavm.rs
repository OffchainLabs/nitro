// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::ops::{Add, AddAssign, Sub, SubAssign};

use ArbValueType::{F32, F64, I32 as VI32, I64 as VI64};
use IBinOpType::{
    Add as IAdd, And, DivS, DivU, Mul, Or, RemS, RemU, Rotl, Rotr, Shl, ShrS, ShrU, Sub as ISub,
    Xor,
};
use IRelOpType::{Eq as IEq, Ge, Gt, Le, Lt, Ne};
use IUnOpType::{Clz, Ctz, Popcnt};
use IntegerValType::{I32, I64};
use arbutil::{Bytes32, Color, DebugColor};
use eyre::{Result, bail, ensure};
use fnv::FnvHashMap as HashMap;
use serde::{Deserialize, Serialize};
use tiny_keccak::{Hasher, Keccak};
use wasmparser::{BlockType, Operator};

use crate::{
    binary::FloatInstruction,
    internal_func::InternalFunc,
    value::{ArbValueType, FunctionType, IntegerValType},
};

// Wire-format: bincode-reachable as `Opcode::IRelOp(_, IRelOpType, _)` in
// `*.wavm.br`. Append-only.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum IRelOpType {
    Eq,
    Ne,
    Lt,
    Gt,
    Le,
    Ge,
}

fn irelop_type(t: IRelOpType, signed: bool) -> u16 {
    match (t, signed) {
        (IRelOpType::Eq, _) => 0,
        (IRelOpType::Ne, _) => 1,
        (IRelOpType::Lt, true) => 2,
        (IRelOpType::Lt, false) => 3,
        (IRelOpType::Gt, true) => 4,
        (IRelOpType::Gt, false) => 5,
        (IRelOpType::Le, true) => 6,
        (IRelOpType::Le, false) => 7,
        (IRelOpType::Ge, true) => 8,
        (IRelOpType::Ge, false) => 9,
    }
}

// Wire-format: bincode-reachable as `Opcode::IUnOp(_, IUnOpType)` in
// `*.wavm.br`. `#[repr(u8)]` doesn't constrain bincode. Append-only.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[repr(u8)]
pub enum IUnOpType {
    Clz = 0,
    Ctz,
    Popcnt,
}

// Wire-format: bincode-reachable as `Opcode::IBinOp(_, IBinOpType)` in
// `*.wavm.br`. `#[repr(u8)]` doesn't constrain bincode. Append-only.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[repr(u8)]
pub enum IBinOpType {
    Add = 0,
    Sub,
    Mul,
    DivS,
    DivU,
    RemS,
    RemU,
    And,
    Or,
    Xor,
    Shl,
    ShrS,
    ShrU,
    Rotl,
    Rotr,
}

// Two encodings, each used in a different context:
//  - wasmdb cached modules (wavm_serialize.rs):         stable `Opcode::repr()` u16
//  - committed `*.wavm.br` replay binary (machine.rs):  bincode discriminant
// Both must stay stable; the rules below cover each.
//
// WIRE-FORMAT SYNC: persisted WAVM modules identify each opcode by its `repr()`
// value (a stable u16), not by Rust enum variant order. When adding a new variant
// here you MUST also:
//   1. extend `Opcode::repr()` below with a fresh, unique value, and
//   2. extend `Opcode::from_repr` below with the inverse arm, and
//   3. add the variant (or a representative sub-arg combination) to `all_known_opcodes` in the
//      `wavm_serialize::tests` module.
// The tests `every_known_opcode_round_trips` and `every_decodable_repr_round_trips`
// will fail at CI time if these three pieces drift out of sync.
//
// Note: `Machine::serialize_binary` / `Machine::new_from_wavm` (see `machine.rs`)
// still use bincode over `Vec<Module>` for the on-disk WAVM replay binary
// (`*.wavm.br`). Bincode reaches `Opcode` transitively via
// `Function::code: Vec<Instruction>` and encodes each variant by its
// declaration-order discriminant, so reordering variants would silently break
// every committed replay binary on disk.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum Opcode {
    Unreachable,
    Nop,

    Return,
    Call,
    CallIndirect,

    Drop,
    Select,

    LocalGet,
    LocalSet,
    GlobalGet,
    GlobalSet,

    MemoryLoad {
        /// The type we are loading into.
        ty: ArbValueType,
        /// How many bytes in memory we are loading from.
        bytes: u8,
        /// When bytes matches the type's size, this is irrelevant and should be false.
        signed: bool,
    },
    MemoryStore {
        /// The type we are storing from.
        ty: ArbValueType,
        /// How many bytes in memory we are storing into.
        bytes: u8,
    },

    MemorySize,
    MemoryGrow,

    I32Const,
    I64Const,
    F32Const,
    F64Const,

    I32Eqz,
    I64Eqz,
    IRelOp(IntegerValType, IRelOpType, bool),

    I32WrapI64,
    I64ExtendI32(bool),

    /// Parameterized by destination type, then source type
    Reinterpret(ArbValueType, ArbValueType),

    /// Parameterized by the number of source bits
    I32ExtendS(u8),
    /// Parameterized by the number of source bits
    I64ExtendS(u8),

    IUnOp(IntegerValType, IUnOpType),
    IBinOp(IntegerValType, IBinOpType),

    // Custom opcodes not in WASM. Documented more in "Custom opcodes.md".
    /// Custom opcode not in wasm.
    InitFrame,
    /// Unconditional jump to an arbitrary point in code.
    ArbitraryJump,
    /// Conditional jump to an arbitrary point in code.
    ArbitraryJumpIf,
    /// Pop a value from the value stack and push it to the internal stack
    MoveFromStackToInternal,
    /// Pop a value from the internal stack and push it to the value stack
    MoveFromInternalToStack,
    /// Duplicate the top value on the stack
    Dup,
    /// Call a function in a different module
    CrossModuleCall,
    /// Call a function in a different module, acting as the caller's module
    CrossModuleForward,
    /// Call a function in a different module provided via the stack
    CrossModuleInternalCall,
    /// Call a caller module's internal method with a given function offset
    CallerModuleInternalCall,
    /// Gets bytes32 from global state
    GetGlobalStateBytes32,
    /// Sets bytes32 in global state
    SetGlobalStateBytes32,
    /// Gets u64 from global state
    GetGlobalStateU64,
    /// Sets u64 in global state
    SetGlobalStateU64,
    /// Reads the preimage of a hash in-place into the pointer on the stack at an offset
    ReadPreImage,
    /// Reads the current inbox message into the pointer on the stack at an offset
    ReadInboxMessage,
    /// Dynamically adds a module to the replay machine
    LinkModule,
    /// Dynamically removes the last module to the replay machine
    UnlinkModule,
    /// Stop exexcuting the machine and move to the finished status
    HaltAndSetFinished,
    /// create cothread (cannot be called from cothread)
    NewCoThread,
    /// pop cothread (cannot be called from cothread)
    PopCoThread,
    /// switch between main and a cothread
    SwitchThread,
    /// Validates the DACertificate certificate before allowing ReadPreImage to access it
    ValidateCertificate,
    /// Copies the `ParentChainInput` selected by argument data to the pointer on the stack
    GetParentChainInput,
    /// Stop executing the machine and move to the yielded status
    HaltAndSetYielded,
}

impl Opcode {
    pub fn repr(self) -> u16 {
        match self {
            Opcode::Unreachable => 0x00,
            Opcode::Nop => 0x01,
            Opcode::Return => 0x0F,
            Opcode::Call => 0x10,
            Opcode::CallIndirect => 0x11,
            Opcode::Drop => 0x1A,
            Opcode::Select => 0x1B,
            Opcode::LocalGet => 0x20,
            Opcode::LocalSet => 0x21,
            Opcode::GlobalGet => 0x23,
            Opcode::GlobalSet => 0x24,
            Opcode::MemoryLoad { ty, bytes, signed } => match (ty, bytes, signed) {
                (ArbValueType::I32, 4, false) => 0x28,
                (ArbValueType::I64, 8, false) => 0x29,
                (ArbValueType::F32, 4, false) => 0x2A,
                (ArbValueType::F64, 8, false) => 0x2B,
                (ArbValueType::I32, 1, true) => 0x2C,
                (ArbValueType::I32, 1, false) => 0x2D,
                (ArbValueType::I32, 2, true) => 0x2E,
                (ArbValueType::I32, 2, false) => 0x2F,
                (ArbValueType::I64, 1, true) => 0x30,
                (ArbValueType::I64, 1, false) => 0x31,
                (ArbValueType::I64, 2, true) => 0x32,
                (ArbValueType::I64, 2, false) => 0x33,
                (ArbValueType::I64, 4, true) => 0x34,
                (ArbValueType::I64, 4, false) => 0x35,
                _ => panic!(
                    "Unsupported memory load of type {ty:?} from {bytes} bytes with signed {signed}",
                ),
            },
            Opcode::MemoryStore { ty, bytes } => match (ty, bytes) {
                (ArbValueType::I32, 4) => 0x36,
                (ArbValueType::I64, 8) => 0x37,
                (ArbValueType::F32, 4) => 0x38,
                (ArbValueType::F64, 8) => 0x39,
                (ArbValueType::I32, 1) => 0x3A,
                (ArbValueType::I32, 2) => 0x3B,
                (ArbValueType::I64, 1) => 0x3C,
                (ArbValueType::I64, 2) => 0x3D,
                (ArbValueType::I64, 4) => 0x3E,
                _ => panic!("Unsupported memory store of type {ty:?} to {bytes} bytes",),
            },
            Opcode::MemorySize => 0x3F,
            Opcode::MemoryGrow => 0x40,
            Opcode::I32Const => 0x41,
            Opcode::I64Const => 0x42,
            Opcode::F32Const => 0x43,
            Opcode::F64Const => 0x44,
            Opcode::I32Eqz => 0x45,
            Opcode::I64Eqz => 0x50,
            Opcode::IRelOp(w, op, signed) => match w {
                IntegerValType::I32 => 0x46 + irelop_type(op, signed),
                IntegerValType::I64 => 0x51 + irelop_type(op, signed),
            },
            Opcode::IUnOp(w, op) => match w {
                IntegerValType::I32 => 0x67 + (op as u16),
                IntegerValType::I64 => 0x79 + (op as u16),
            },
            Opcode::IBinOp(w, op) => match w {
                IntegerValType::I32 => 0x6a + (op as u16),
                IntegerValType::I64 => 0x7c + (op as u16),
            },
            Opcode::I32WrapI64 => 0xA7,
            Opcode::I64ExtendI32(signed) => match signed {
                true => 0xac,
                false => 0xad,
            },
            Opcode::Reinterpret(dest, source) => match (dest, source) {
                (ArbValueType::I32, ArbValueType::F32) => 0xBC,
                (ArbValueType::I64, ArbValueType::F64) => 0xBD,
                (ArbValueType::F32, ArbValueType::I32) => 0xBE,
                (ArbValueType::F64, ArbValueType::I64) => 0xBF,
                _ => panic!("Unsupported reinterpret to {dest:?} from {source:?}"),
            },
            Opcode::I32ExtendS(x) => match x {
                8 => 0xC0,
                16 => 0xC1,
                _ => panic!("Unsupported {self:?}"),
            },
            Opcode::I64ExtendS(x) => match x {
                8 => 0xC2,
                16 => 0xC3,
                32 => 0xC4,
                _ => panic!("Unsupported {self:?}"),
            },
            // Internal instructions:
            Opcode::InitFrame => 0x8002,
            Opcode::ArbitraryJump => 0x8003,
            Opcode::ArbitraryJumpIf => 0x8004,
            Opcode::MoveFromStackToInternal => 0x8005,
            Opcode::MoveFromInternalToStack => 0x8006,
            Opcode::Dup => 0x8008,
            Opcode::CrossModuleCall => 0x8009,
            Opcode::CrossModuleForward => 0x800B,
            Opcode::CrossModuleInternalCall => 0x800C,
            Opcode::CallerModuleInternalCall => 0x800A,
            Opcode::GetGlobalStateBytes32 => 0x8010,
            Opcode::SetGlobalStateBytes32 => 0x8011,
            Opcode::GetGlobalStateU64 => 0x8012,
            Opcode::SetGlobalStateU64 => 0x8013,
            Opcode::ValidateCertificate => 0x8019,
            Opcode::ReadPreImage => 0x8020,
            Opcode::ReadInboxMessage => 0x8021,
            Opcode::LinkModule => 0x8023,
            Opcode::UnlinkModule => 0x8024,
            Opcode::HaltAndSetFinished => 0x8022,
            Opcode::NewCoThread => 0x8030,
            Opcode::PopCoThread => 0x8031,
            Opcode::SwitchThread => 0x8032,
            Opcode::GetParentChainInput => 0x8033,
            Opcode::HaltAndSetYielded => 0x8034,
        }
    }

    pub fn is_host_io(self) -> bool {
        matches!(
            self,
            Opcode::GetGlobalStateBytes32
                | Opcode::SetGlobalStateBytes32
                | Opcode::GetGlobalStateU64
                | Opcode::SetGlobalStateU64
                | Opcode::ValidateCertificate
                | Opcode::ReadPreImage
                | Opcode::ReadInboxMessage
                | Opcode::GetParentChainInput
        )
    }

    /// Inverse of `Opcode::repr()`. Picks canonical sub-arguments where `repr()` is lossy
    /// (currently only `IRelOp::Eq`/`Ne`, where `signed` does not affect the wire form).
    pub fn from_repr(repr: u16) -> Result<Self> {
        Ok(match repr {
            0x00 => Opcode::Unreachable,
            0x01 => Opcode::Nop,
            0x0F => Opcode::Return,
            0x10 => Opcode::Call,
            0x11 => Opcode::CallIndirect,
            0x1A => Opcode::Drop,
            0x1B => Opcode::Select,
            0x20 => Opcode::LocalGet,
            0x21 => Opcode::LocalSet,
            0x23 => Opcode::GlobalGet,
            0x24 => Opcode::GlobalSet,

            // Memory loads
            0x28 => Opcode::MemoryLoad {
                ty: VI32,
                bytes: 4,
                signed: false,
            },
            0x29 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 8,
                signed: false,
            },
            0x2A => Opcode::MemoryLoad {
                ty: F32,
                bytes: 4,
                signed: false,
            },
            0x2B => Opcode::MemoryLoad {
                ty: F64,
                bytes: 8,
                signed: false,
            },
            0x2C => Opcode::MemoryLoad {
                ty: VI32,
                bytes: 1,
                signed: true,
            },
            0x2D => Opcode::MemoryLoad {
                ty: VI32,
                bytes: 1,
                signed: false,
            },
            0x2E => Opcode::MemoryLoad {
                ty: VI32,
                bytes: 2,
                signed: true,
            },
            0x2F => Opcode::MemoryLoad {
                ty: VI32,
                bytes: 2,
                signed: false,
            },
            0x30 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 1,
                signed: true,
            },
            0x31 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 1,
                signed: false,
            },
            0x32 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 2,
                signed: true,
            },
            0x33 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 2,
                signed: false,
            },
            0x34 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 4,
                signed: true,
            },
            0x35 => Opcode::MemoryLoad {
                ty: VI64,
                bytes: 4,
                signed: false,
            },

            // Memory stores
            0x36 => Opcode::MemoryStore { ty: VI32, bytes: 4 },
            0x37 => Opcode::MemoryStore { ty: VI64, bytes: 8 },
            0x38 => Opcode::MemoryStore { ty: F32, bytes: 4 },
            0x39 => Opcode::MemoryStore { ty: F64, bytes: 8 },
            0x3A => Opcode::MemoryStore { ty: VI32, bytes: 1 },
            0x3B => Opcode::MemoryStore { ty: VI32, bytes: 2 },
            0x3C => Opcode::MemoryStore { ty: VI64, bytes: 1 },
            0x3D => Opcode::MemoryStore { ty: VI64, bytes: 2 },
            0x3E => Opcode::MemoryStore { ty: VI64, bytes: 4 },

            0x3F => Opcode::MemorySize,
            0x40 => Opcode::MemoryGrow,

            0x41 => Opcode::I32Const,
            0x42 => Opcode::I64Const,
            0x43 => Opcode::F32Const,
            0x44 => Opcode::F64Const,
            0x45 => Opcode::I32Eqz,
            0x50 => Opcode::I64Eqz,

            // I32 IRelOp 0x46..=0x4F (Eq/Ne ignore `signed`; canonical = false)
            0x46 => Opcode::IRelOp(I32, IEq, false),
            0x47 => Opcode::IRelOp(I32, Ne, false),
            0x48 => Opcode::IRelOp(I32, Lt, true),
            0x49 => Opcode::IRelOp(I32, Lt, false),
            0x4A => Opcode::IRelOp(I32, Gt, true),
            0x4B => Opcode::IRelOp(I32, Gt, false),
            0x4C => Opcode::IRelOp(I32, Le, true),
            0x4D => Opcode::IRelOp(I32, Le, false),
            0x4E => Opcode::IRelOp(I32, Ge, true),
            0x4F => Opcode::IRelOp(I32, Ge, false),

            // I64 IRelOp 0x51..=0x5A
            0x51 => Opcode::IRelOp(I64, IEq, false),
            0x52 => Opcode::IRelOp(I64, Ne, false),
            0x53 => Opcode::IRelOp(I64, Lt, true),
            0x54 => Opcode::IRelOp(I64, Lt, false),
            0x55 => Opcode::IRelOp(I64, Gt, true),
            0x56 => Opcode::IRelOp(I64, Gt, false),
            0x57 => Opcode::IRelOp(I64, Le, true),
            0x58 => Opcode::IRelOp(I64, Le, false),
            0x59 => Opcode::IRelOp(I64, Ge, true),
            0x5A => Opcode::IRelOp(I64, Ge, false),

            // I32 IUnOp 0x67..=0x69
            0x67 => Opcode::IUnOp(I32, Clz),
            0x68 => Opcode::IUnOp(I32, Ctz),
            0x69 => Opcode::IUnOp(I32, Popcnt),

            // I32 IBinOp 0x6a..=0x78
            0x6a => Opcode::IBinOp(I32, IAdd),
            0x6b => Opcode::IBinOp(I32, ISub),
            0x6c => Opcode::IBinOp(I32, Mul),
            0x6d => Opcode::IBinOp(I32, DivS),
            0x6e => Opcode::IBinOp(I32, DivU),
            0x6f => Opcode::IBinOp(I32, RemS),
            0x70 => Opcode::IBinOp(I32, RemU),
            0x71 => Opcode::IBinOp(I32, And),
            0x72 => Opcode::IBinOp(I32, Or),
            0x73 => Opcode::IBinOp(I32, Xor),
            0x74 => Opcode::IBinOp(I32, Shl),
            0x75 => Opcode::IBinOp(I32, ShrS),
            0x76 => Opcode::IBinOp(I32, ShrU),
            0x77 => Opcode::IBinOp(I32, Rotl),
            0x78 => Opcode::IBinOp(I32, Rotr),

            // I64 IUnOp 0x79..=0x7B
            0x79 => Opcode::IUnOp(I64, Clz),
            0x7A => Opcode::IUnOp(I64, Ctz),
            0x7B => Opcode::IUnOp(I64, Popcnt),

            // I64 IBinOp 0x7c..=0x8a
            0x7c => Opcode::IBinOp(I64, IAdd),
            0x7d => Opcode::IBinOp(I64, ISub),
            0x7e => Opcode::IBinOp(I64, Mul),
            0x7f => Opcode::IBinOp(I64, DivS),
            0x80 => Opcode::IBinOp(I64, DivU),
            0x81 => Opcode::IBinOp(I64, RemS),
            0x82 => Opcode::IBinOp(I64, RemU),
            0x83 => Opcode::IBinOp(I64, And),
            0x84 => Opcode::IBinOp(I64, Or),
            0x85 => Opcode::IBinOp(I64, Xor),
            0x86 => Opcode::IBinOp(I64, Shl),
            0x87 => Opcode::IBinOp(I64, ShrS),
            0x88 => Opcode::IBinOp(I64, ShrU),
            0x89 => Opcode::IBinOp(I64, Rotl),
            0x8a => Opcode::IBinOp(I64, Rotr),

            0xA7 => Opcode::I32WrapI64,
            0xAC => Opcode::I64ExtendI32(true),
            0xAD => Opcode::I64ExtendI32(false),

            0xBC => Opcode::Reinterpret(VI32, F32),
            0xBD => Opcode::Reinterpret(VI64, F64),
            0xBE => Opcode::Reinterpret(F32, VI32),
            0xBF => Opcode::Reinterpret(F64, VI64),

            0xC0 => Opcode::I32ExtendS(8),
            0xC1 => Opcode::I32ExtendS(16),
            0xC2 => Opcode::I64ExtendS(8),
            0xC3 => Opcode::I64ExtendS(16),
            0xC4 => Opcode::I64ExtendS(32),

            // Internal / Arbitrum-specific opcodes
            0x8002 => Opcode::InitFrame,
            0x8003 => Opcode::ArbitraryJump,
            0x8004 => Opcode::ArbitraryJumpIf,
            0x8005 => Opcode::MoveFromStackToInternal,
            0x8006 => Opcode::MoveFromInternalToStack,
            0x8008 => Opcode::Dup,
            0x8009 => Opcode::CrossModuleCall,
            0x800A => Opcode::CallerModuleInternalCall,
            0x800B => Opcode::CrossModuleForward,
            0x800C => Opcode::CrossModuleInternalCall,
            0x8010 => Opcode::GetGlobalStateBytes32,
            0x8011 => Opcode::SetGlobalStateBytes32,
            0x8012 => Opcode::GetGlobalStateU64,
            0x8013 => Opcode::SetGlobalStateU64,
            0x8019 => Opcode::ValidateCertificate,
            0x8020 => Opcode::ReadPreImage,
            0x8021 => Opcode::ReadInboxMessage,
            0x8022 => Opcode::HaltAndSetFinished,
            0x8023 => Opcode::LinkModule,
            0x8024 => Opcode::UnlinkModule,
            0x8030 => Opcode::NewCoThread,
            0x8031 => Opcode::PopCoThread,
            0x8032 => Opcode::SwitchThread,
            0x8033 => Opcode::GetParentChainInput,
            0x8034 => Opcode::HaltAndSetYielded,

            other => bail!("wavm decode: unknown opcode repr 0x{other:04X}"),
        })
    }
}

pub type FloatingPointImpls = HashMap<FloatInstruction, (u32, u32)>;

// Fields are serialized in declaration order; swapping or
// inserting breaks every committed replay binary. Append-only.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Instruction {
    pub opcode: Opcode,
    pub argument_data: u64,
    pub proving_argument_data: Option<Bytes32>,
}

fn pack_call_indirect(table: u32, ty: u32) -> u64 {
    u64::from(table) | (u64::from(ty) << 32)
}

pub fn unpack_call_indirect(data: u64) -> (u32, u32) {
    (data as u32, (data >> 32) as u32)
}

pub fn pack_cross_module_call(module: u32, func: u32) -> u64 {
    u64::from(func) | (u64::from(module) << 32)
}

pub fn unpack_cross_module_call(data: u64) -> (u32, u32) {
    ((data >> 32) as u32, data as u32)
}

impl Instruction {
    #[must_use]
    pub fn simple(opcode: Opcode) -> Instruction {
        Instruction {
            opcode,
            argument_data: 0,
            proving_argument_data: None,
        }
    }

    #[must_use]
    pub fn with_data(opcode: Opcode, argument_data: u64) -> Instruction {
        Instruction {
            opcode,
            argument_data,
            proving_argument_data: None,
        }
    }

    pub fn get_proving_argument_data(self) -> Bytes32 {
        if let Some(data) = self.proving_argument_data {
            data
        } else {
            let mut b = [0u8; 32];
            b[24..].copy_from_slice(&self.argument_data.to_be_bytes());
            Bytes32(b)
        }
    }

    pub fn serialize_for_proof(code: &[Self]) -> Vec<u8> {
        let mut data = Vec::with_capacity(1 + 34 * code.len());
        data.push(code.len() as u8);
        for inst in code {
            data.extend(inst.opcode.repr().to_be_bytes());
            data.extend(inst.get_proving_argument_data());
        }
        data
    }

    pub fn hash(code: &[Self]) -> Bytes32 {
        let mut h = Keccak::v256();
        h.update(b"Instructions:");
        h.update(&(code.len() as u8).to_be_bytes());
        for inst in code {
            h.update(&inst.opcode.repr().to_be_bytes());
            h.update(inst.get_proving_argument_data().as_ref());
        }
        let mut out = [0u8; 32];
        h.finalize(&mut out);
        out.into()
    }
}

/// Note: An Unreachable stack state is equal to any other stack state.
/// That's because an unreachable code path merging with another code path
/// will not have a mismatch in the stack contents.
#[derive(Clone, Copy, Debug)]
enum StackState {
    Reachable(usize),
    Unreachable,
}

impl Add<isize> for StackState {
    type Output = Self;

    fn add(self, rhs: isize) -> Self {
        match self {
            Self::Reachable(x) => {
                if rhs > 0 {
                    Self::Reachable(x.checked_add(rhs as usize).unwrap())
                } else {
                    Self::Reachable(
                        x.checked_sub(rhs.unsigned_abs())
                            .expect("Stack state underflow"),
                    )
                }
            }
            Self::Unreachable => self,
        }
    }
}

impl Sub<isize> for StackState {
    type Output = Self;

    #[allow(clippy::suspicious_arithmetic_impl)]
    fn sub(self, rhs: isize) -> Self {
        self + rhs.checked_neg().unwrap()
    }
}

impl AddAssign<isize> for StackState {
    fn add_assign(&mut self, rhs: isize) {
        *self = *self + rhs;
    }
}

impl SubAssign<isize> for StackState {
    fn sub_assign(&mut self, rhs: isize) {
        *self = *self - rhs;
    }
}

impl PartialEq for StackState {
    fn eq(&self, other: &Self) -> bool {
        match (self, other) {
            (Self::Reachable(x), Self::Reachable(y)) => x == y,
            _ => true,
        }
    }
}

impl Sub for StackState {
    type Output = isize;

    fn sub(self, rhs: Self) -> Self::Output {
        let Self::Reachable(s) = self else { return 0 };
        let Self::Reachable(rhs) = rhs else { return 0 };
        s as isize - rhs as isize
    }
}

pub fn wasm_to_wavm(
    code: &[Operator<'_>],
    out: &mut Vec<Instruction>,
    fp_impls: &FloatingPointImpls,
    func_types: &[FunctionType],
    all_types: &[FunctionType],
    all_types_func_idx: u32,
    internals_offset: u32,
    name: &str,
    max_ops: usize,
) -> Result<()> {
    use Operator::*;

    let mut stack = StackState::Reachable(0);
    let func_ty = &all_types[all_types_func_idx as usize];

    macro_rules! op {
        ($first:ident $(,$opcode:ident)*) => {
            $first $(| $opcode)*
        };
    }
    macro_rules! dot {
        ($first:ident $(,$opcode:ident)*) => {
            $first { .. } $(| $opcode { .. })*
        };
    }
    /// emits an instruction, enforcing the `max_ops` limit (0 means unlimited)
    macro_rules! emit {
        ($inst:expr_2021) => {{
            ensure!(max_ops == 0 || out.len() < max_ops, "too many wavm opcodes");
            out.push($inst);
        }};
    }
    macro_rules! opcode {
        ($opcode:ident ($($inside:expr_2021),*)) => {{
            emit!(Instruction::simple(Opcode::$opcode($($inside,)*)));
        }};
        ($opcode:ident ($($inside:expr_2021),*), @push $delta:expr_2021) => {{
            emit!(Instruction::simple(Opcode::$opcode($($inside,)*)));
            stack += $delta;
        }};
        ($opcode:ident ($($inside:expr_2021),*), @pop $delta:expr_2021) => {{
            emit!(Instruction::simple(Opcode::$opcode($($inside,)*)));
            stack -= $delta;
        }};
        ($opcode:ident) => {{
            emit!(Instruction::simple(Opcode::$opcode));
        }};
        ($opcode:ident, @push $delta:expr_2021) => {{
            emit!(Instruction::simple(Opcode::$opcode));
            stack += $delta;
        }};
        ($opcode:ident, @pop $delta:expr_2021) => {{
            emit!(Instruction::simple(Opcode::$opcode));
            stack -= $delta;
        }};
        ($opcode:ident, $value:expr_2021) => {{
            emit!(Instruction::with_data(Opcode::$opcode, $value));
        }};
        ($opcode:ident, $value:expr_2021, @push $delta:expr_2021) => {{
            emit!(Instruction::with_data(Opcode::$opcode, $value));
            stack += $delta;
        }};
        ($opcode:ident, $value:expr_2021, @pop $delta:expr_2021) => {{
            emit!(Instruction::with_data(Opcode::$opcode, $value));
            stack -= $delta;
        }};
        (@cross, $module:expr_2021, $func:expr_2021) => {
            emit!(Instruction::with_data(
                Opcode::CrossModuleCall,
                pack_cross_module_call($module, $func),
            ));
        };
    }
    macro_rules! load {
        ($type:ident, $memory:expr_2021, $bytes:expr_2021, $signed:ident) => {{
            ensure!($memory.memory == 0, "multi-memory proposal not supported");
            let op = Opcode::MemoryLoad {
                ty: ArbValueType::$type,
                bytes: $bytes,
                signed: $signed,
            };
            emit!(Instruction::with_data(op, $memory.offset));
        }};
    }
    macro_rules! store {
        ($type:ident, $memory:expr_2021, $bytes:expr_2021) => {{
            ensure!($memory.memory == 0, "multi-memory proposal not supported");
            let op = Opcode::MemoryStore {
                ty: ArbValueType::$type,
                bytes: $bytes,
            };
            emit!(Instruction::with_data(op, $memory.offset));
            stack -= 2;
        }};
    }
    macro_rules! compare {
        ($type:ident, $rel:ident, $signed:expr_2021) => {{
            let op = Opcode::IRelOp(IntegerValType::$type, IRelOpType::$rel, $signed);
            emit!(Instruction::simple(op));
            stack -= 1;
        }};
    }
    macro_rules! unary {
        ($type:ident, $op:ident) => {{
            let op = Opcode::IUnOp(IntegerValType::$type, IUnOpType::$op);
            emit!(Instruction::simple(op));
        }};
    }
    macro_rules! binary {
        ($type:ident, $op:ident) => {{
            let op = Opcode::IBinOp(IntegerValType::$type, IBinOpType::$op);
            emit!(Instruction::simple(op));
            stack -= 1;
        }};
    }
    macro_rules! reinterpret {
        ($dest:ident, $source:ident) => {{
            let op = Opcode::Reinterpret(ArbValueType::$dest, ArbValueType::$source);
            emit!(Instruction::simple(op));
        }};
    }
    macro_rules! call {
        ($func:expr_2021) => {{
            let ty = &func_types[($func) as usize];
            let delta = ty.outputs.len() as isize - ty.inputs.len() as isize;
            opcode!(Call, ($func).into(), @push delta)
        }}
    }
    macro_rules! float {
        ($func:ident) => {
            float!(@impl $func)
        };
        ($func:ident $(,$data:ident)+) => {
            float!(@impl $func($($data),+))
        };
        (@impl $func:expr_2021) => {{
            #[allow(unused_imports)]
            use crate::{
                binary::{FloatInstruction::*, FloatType::*, FloatUnOp::*, FloatBinOp::*, FloatRelOp::*},
                value::IntegerValType::*,
            };

            let func = $func;
            let sig = func.signature();
            let Some((module, func)) = fp_impls.get(&func) else {
                bail!("No implementation for floating point operation {} in {}", func.debug_red(), name.red());
            };

            // Reinterpret float args into ints
            for &arg in sig.inputs.iter().rev() {
                match arg {
                    ArbValueType::I32 | ArbValueType::I64 => {}
                    ArbValueType::F32 => reinterpret!(I32, F32),
                    ArbValueType::F64 => reinterpret!(I64, F64),
                    _ => bail!("Floating point operation {:?} has bad args", &func),
                }
                opcode!(MoveFromStackToInternal)
            }
            for _ in &sig.inputs {
                opcode!(MoveFromInternalToStack)
            }
            opcode!(@cross, *module, *func);

            // Reinterpret returned ints that should be floats into floats
            let outputs = sig.outputs;
            match outputs.as_slice() {
                &[ArbValueType::I32] => {}
                &[ArbValueType::I64] => {}
                &[ArbValueType::F32] => reinterpret!(F32, I32),
                &[ArbValueType::F64] => reinterpret!(F64, I64),
                _ => panic!("Floating point op {:?} should have 1 output but has {}", func, outputs.len()),
            }

            stack += outputs.len() as isize - sig.inputs.len() as isize;
        }};
    }

    /// represents a wasm scope
    #[derive(Debug)]
    enum Scope {
        /// block type, jumps, and height afterward
        Simple(BlockType, Vec<usize>, StackState),
        /// block type, start, height before, and height afterward
        Loop(BlockType, usize, StackState, StackState),
        /// block type, jumps, start, height before, and height afterward
        IfElse(BlockType, Vec<usize>, Option<usize>, StackState, StackState),
    }
    let mut scopes = vec![Scope::Simple(
        BlockType::FuncType(all_types_func_idx),
        vec![],
        StackState::Reachable(func_ty.outputs.len()),
    )]; // start with the func's scope

    let block_type_params = |ty: BlockType| -> usize {
        match ty {
            BlockType::Empty => 0,
            BlockType::Type(_) => 0,
            BlockType::FuncType(idx) => all_types[idx as usize].inputs.len(),
        }
    };

    let block_type_results = |ty: BlockType| -> usize {
        match ty {
            BlockType::Empty => 0,
            BlockType::Type(_) => 1,
            BlockType::FuncType(idx) => all_types[idx as usize].outputs.len(),
        }
    };

    macro_rules! branch {
        ($kind:ident, $depth:expr_2021) => {{
            use Scope::*;
            let mut dest = 0;
            let scope = scopes.len() - $depth as usize - 1;
            let (branch_params, height) = match &scopes[scope] {
                Simple(ty, _, height) | IfElse(ty, .., height) => {
                    (block_type_results(*ty), *height)
                }
                Loop(ty, _, height, _) => {
                    (block_type_params(*ty), *height)
                }
            };
            let mut jump_op = Opcode::$kind;
            if jump_op == Opcode::ArbitraryJumpIf {
                stack -= 1;
            } else {
                assert_eq!(jump_op, Opcode::ArbitraryJump, "unrecognized jump op");
            }
            let stack_if_not_taken = stack;
            let mut jump_to_after = None;
            if stack != height {
                if jump_op == Opcode::ArbitraryJumpIf {
                    opcode!(I32Eqz);
                    jump_to_after = Some(out.len());
                    opcode!(ArbitraryJumpIf);
                }
                let diff = stack - height;
                assert!(diff > 0, "stack doesn't have needed elements for branch");
                for _ in 0..branch_params {
                    opcode!(MoveFromStackToInternal, @pop 1);
                }
                for _ in 0..diff {
                    opcode!(Drop, @pop 1);
                }
                for _ in 0..branch_params {
                    opcode!(MoveFromInternalToStack, @push 1);
                }
                assert_eq!(stack, height);
                jump_op = Opcode::ArbitraryJump;
            }
            match &mut scopes[scope] {
                Simple(_, jumps, ..) | IfElse(_, jumps, ..) => {
                    jumps.push(out.len()); // dest not yet known
                }
                Loop(_, start, ..) => {
                    dest = *start;
                }
            }
            emit!(Instruction::with_data(jump_op, dest as u64));
            if let Some(jump_to_after) = jump_to_after {
                out[jump_to_after].argument_data = out.len() as u64;
                stack = stack_if_not_taken;
            } else if jump_op == Opcode::ArbitraryJump {
                stack = StackState::Unreachable;
            }
        }};
    }
    macro_rules! height_after_block {
        ($ty:expr_2021) => {{
            let ty = $ty;
            stack + block_type_results(*ty) as isize - block_type_params(*ty) as isize
        }};
    }

    for op in code {
        #[rustfmt::skip]
        match op {
            Unreachable => {
                opcode!(Unreachable);
                stack = StackState::Unreachable;
            },
            Nop => {},
            Block { blockty } => {
                scopes.push(Scope::Simple(*blockty, vec![], height_after_block!(blockty)));
            }
            Loop { blockty } => {
                scopes.push(Scope::Loop(*blockty, out.len(), stack, height_after_block!(blockty)));
            }
            If { blockty } => {
                opcode!(I32Eqz);
                stack -= 1; // the else block shouldn't have the conditional that gets popped next instruction
                scopes.push(Scope::IfElse(*blockty, vec![], Some(out.len()), stack, height_after_block!(blockty)));
                opcode!(ArbitraryJumpIf);
            }
            Else => {
                branch!(ArbitraryJump, 0);
                let _ = stack; // silence warning from above (we overwrite stack below so the assignment is unused)

                match scopes.last_mut() {
                    Some(Scope::IfElse(_, _, cond, if_height, _)) if cond.is_some() => {
                        out[cond.unwrap()].argument_data = out.len() as u64;
                        *cond = None;
                        stack = *if_height;
                    }
                    x => bail!("malformed if-else scope {x:?}"),
                }
            }

            unsupported @ dot!(Try, Catch, Throw, Rethrow, ThrowRef, TryTable) => {
                bail!("exception-handling extension not supported {unsupported:?}")
            },

            End => {
                let (jumps, dest, height) = match scopes.pop().unwrap() {
                    Scope::Simple(_, jumps, height) => (jumps, out.len(), height),
                    Scope::Loop(_, dest, _, height) => (vec![], dest, height),
                    Scope::IfElse(_, mut jumps, cond, _, height) => {
                        jumps.extend(cond);
                        (jumps, out.len(), height)
                    },
                };
                for jump in jumps {
                    out[jump].argument_data = dest as u64;
                }
                assert_eq!(stack, height, "unexpected stack height at end of block");
                stack = height;
            }
            Br { relative_depth } => branch!(ArbitraryJump, *relative_depth),
            BrIf { relative_depth } => branch!(ArbitraryJumpIf, *relative_depth),
            BrTable { targets } => {
                let start_stack = stack;
                // evaluate each branch
                let mut subjumps = vec![];
                for (index, target) in targets.targets().enumerate() {
                    opcode!(Dup, @push 1);
                    opcode!(I32Const, index as u64, @push 1);
                    compare!(I32, Eq, false);
                    subjumps.push((out.len(), target?));
                    opcode!(ArbitraryJumpIf, @pop 1);
                }

                // nothing matched: drop the index and jump to the default.
                opcode!(Drop, @pop 1);
                branch!(ArbitraryJump, targets.default());

                // simulate a jump table of branches
                for (jump, branch) in subjumps {
                    out[jump].argument_data = out.len() as u64;
                    stack = start_stack;
                    opcode!(Drop, @pop 1);
                    branch!(ArbitraryJump, branch);
                }
            }
            Return => branch!(ArbitraryJump, scopes.len() - 1),
            Call { function_index } => call!(*function_index),

            CallIndirect { type_index, table_index, .. } => {
                let ty = &all_types[*type_index as usize];
                let delta = ty.outputs.len() as isize - ty.inputs.len() as isize;
                opcode!(CallIndirect, pack_call_indirect(*table_index, *type_index), @push delta - 1);
            }

            unsupported @ dot!(ReturnCall, ReturnCallIndirect) => {
                bail!("tail-call extension not supported {unsupported:?}")
            }

            unsupported @ dot!(CallRef, ReturnCallRef) => {
                bail!("typed function references extension not supported {unsupported:?}")
            }

            unsupported @ (dot!(Delegate) | op!(CatchAll)) => {
                bail!("exception-handling extension not supported {unsupported:?}")
            },

            Drop => opcode!(Drop, @pop 1),
            Select => opcode!(Select, @pop 2),

            unsupported @ dot!(TypedSelect) => {
                bail!("reference-types extension not supported {unsupported:?}")
            },

            LocalGet { local_index } => opcode!(LocalGet, *local_index as u64, @push 1),
            LocalSet { local_index } => opcode!(LocalSet, *local_index as u64, @pop 1),
            LocalTee { local_index } => {
                opcode!(Dup);
                opcode!(LocalSet, *local_index as u64);
            },
            GlobalGet { global_index } => opcode!(GlobalGet, *global_index as u64, @push 1),
            GlobalSet { global_index } => opcode!(GlobalSet, *global_index as u64, @pop 1),
            I32Load { memarg } => load!(I32, memarg, 4, false),
            I64Load { memarg } => load!(I64, memarg, 8, false),
            F32Load { memarg } => load!(F32, memarg, 4, false),
            F64Load { memarg } => load!(F64, memarg, 8, false),
            I32Load8S { memarg } => load!(I32, memarg, 1, true),
            I32Load8U { memarg } => load!(I32, memarg, 1, false),
            I32Load16S { memarg } => load!(I32, memarg, 2, true),
            I32Load16U { memarg } => load!(I32, memarg, 2, false),
            I64Load8S { memarg } => load!(I64, memarg, 1, true),
            I64Load8U { memarg } => load!(I64, memarg, 1, false),
            I64Load16S { memarg } => load!(I64, memarg, 2, true),
            I64Load16U { memarg } => load!(I64, memarg, 2, false),
            I64Load32S { memarg } => load!(I64, memarg, 4, true),
            I64Load32U { memarg } => load!(I64, memarg, 4, false),
            I32Store { memarg } => store!(I32, memarg, 4),
            I64Store { memarg } => store!(I64, memarg, 8),
            F32Store { memarg } => store!(F32, memarg, 4),
            F64Store { memarg } => store!(F64, memarg, 8),
            I32Store8 { memarg } => store!(I32, memarg, 1),
            I32Store16 { memarg } => store!(I32, memarg, 2),
            I64Store8 { memarg } => store!(I64, memarg, 1),
            I64Store16 { memarg } => store!(I64, memarg, 2),
            I64Store32 { memarg } => store!(I64, memarg, 4),
            MemorySize { mem } => {
                ensure!(*mem == 0, "MemorySize args must be 0");
                opcode!(MemorySize, @push 1)
            }
            MemoryGrow { mem } => {
                ensure!(*mem == 0, "MemoryGrow args must be 0");
                opcode!(MemoryGrow)
            }
            I32Const { value } => opcode!(I32Const, *value as u32 as u64, @push 1),
            I64Const { value } => opcode!(I64Const, *value as u64,        @push 1),
            F32Const { value } => opcode!(F32Const, value.bits() as u64,  @push 1),
            F64Const { value } => opcode!(F64Const, value.bits(),         @push 1),

            unsupported @ (dot!(RefNull) | op!(RefIsNull) | dot!(RefFunc, RefEq)) => {
                bail!("reference-types extension not supported {unsupported:?}")
            },

            unsupported @ dot!(RefAsNonNull, BrOnNull, BrOnNonNull) => {
                bail!("typed function references extension not supported {unsupported:?}")
            }

            I32Eqz => opcode!(I32Eqz),
            I32Eq => compare!(I32, Eq, false),
            I32Ne => compare!(I32, Ne, false),
            I32LtS => compare!(I32, Lt, true),
            I32LtU => compare!(I32, Lt, false),
            I32GtS => compare!(I32, Gt, true),
            I32GtU => compare!(I32, Gt, false),
            I32LeS => compare!(I32, Le, true),
            I32LeU => compare!(I32, Le, false),
            I32GeS => compare!(I32, Ge, true),
            I32GeU => compare!(I32, Ge, false),
            I64Eqz => opcode!(I64Eqz),
            I64Eq => compare!(I64, Eq, false),
            I64Ne => compare!(I64, Ne, false),
            I64LtS => compare!(I64, Lt, true),
            I64LtU => compare!(I64, Lt, false),
            I64GtS => compare!(I64, Gt, true),
            I64GtU => compare!(I64, Gt, false),
            I64LeS => compare!(I64, Le, true),
            I64LeU => compare!(I64, Le, false),
            I64GeS => compare!(I64, Ge, true),
            I64GeU => compare!(I64, Ge, false),
            F32Eq => float!(RelOp, F32, Eq),
            F32Ne => float!(RelOp, F32, Ne),
            F32Lt => float!(RelOp, F32, Lt),
            F32Gt => float!(RelOp, F32, Gt),
            F32Le => float!(RelOp, F32, Le),
            F32Ge => float!(RelOp, F32, Ge),
            F64Eq => float!(RelOp, F64, Eq),
            F64Ne => float!(RelOp, F64, Ne),
            F64Lt => float!(RelOp, F64, Lt),
            F64Gt => float!(RelOp, F64, Gt),
            F64Le => float!(RelOp, F64, Le),
            F64Ge => float!(RelOp, F64, Ge),
            I32Clz => unary!(I32, Clz),
            I32Ctz => unary!(I32, Ctz),
            I32Popcnt => unary!(I32, Popcnt),
            I32Add => binary!(I32, Add),
            I32Sub => binary!(I32, Sub),
            I32Mul => binary!(I32, Mul),
            I32DivS => binary!(I32, DivS),
            I32DivU => binary!(I32, DivU),
            I32RemS => binary!(I32, RemS),
            I32RemU => binary!(I32, RemU),
            I32And => binary!(I32, And),
            I32Or => binary!(I32, Or),
            I32Xor => binary!(I32, Xor),
            I32Shl => binary!(I32, Shl),
            I32ShrS => binary!(I32, ShrS),
            I32ShrU => binary!(I32, ShrU),
            I32Rotl => binary!(I32, Rotl),
            I32Rotr => binary!(I32, Rotr),
            I64Clz => unary!(I64, Clz),
            I64Ctz => unary!(I64, Ctz),
            I64Popcnt => unary!(I64, Popcnt),
            I64Add => binary!(I64, Add),
            I64Sub => binary!(I64, Sub),
            I64Mul => binary!(I64, Mul),
            I64DivS => binary!(I64, DivS),
            I64DivU => binary!(I64, DivU),
            I64RemS => binary!(I64, RemS),
            I64RemU => binary!(I64, RemU),
            I64And => binary!(I64, And),
            I64Or => binary!(I64, Or),
            I64Xor => binary!(I64, Xor),
            I64Shl => binary!(I64, Shl),
            I64ShrS => binary!(I64, ShrS),
            I64ShrU => binary!(I64, ShrU),
            I64Rotl => binary!(I64, Rotl),
            I64Rotr => binary!(I64, Rotr),
            F32Abs => float!(UnOp, F32, Abs),
            F32Neg => float!(UnOp, F32, Neg),
            F32Ceil => float!(UnOp, F32, Ceil),
            F32Floor => float!(UnOp, F32, Floor),
            F32Trunc => float!(UnOp, F32, Trunc),
            F32Nearest => float!(UnOp, F32, Nearest),
            F32Sqrt => float!(UnOp, F32, Sqrt),
            F32Add => float!(BinOp, F32, Add),
            F32Sub => float!(BinOp, F32, Sub),
            F32Mul => float!(BinOp, F32, Mul),
            F32Div => float!(BinOp, F32, Div),
            F32Min => float!(BinOp, F32, Min),
            F32Max => float!(BinOp, F32, Max),
            F32Copysign => float!(BinOp, F32, CopySign),
            F64Abs => float!(UnOp, F64, Abs),
            F64Neg => float!(UnOp, F64, Neg),
            F64Ceil => float!(UnOp, F64, Ceil),
            F64Floor => float!(UnOp, F64, Floor),
            F64Trunc => float!(UnOp, F64, Trunc),
            F64Nearest => float!(UnOp, F64, Nearest),
            F64Sqrt => float!(UnOp, F64, Sqrt),
            F64Add => float!(BinOp, F64, Add),
            F64Sub => float!(BinOp, F64, Sub),
            F64Mul => float!(BinOp, F64, Mul),
            F64Div => float!(BinOp, F64, Div),
            F64Min => float!(BinOp, F64, Min),
            F64Max => float!(BinOp, F64, Max),
            F64Copysign => float!(BinOp, F64, CopySign),
            I32WrapI64 => opcode!(I32WrapI64),
            I32TruncF32S => float!(TruncIntOp, I32, F32, false, true),
            I32TruncF32U => float!(TruncIntOp, I32, F32, false, false),
            I32TruncF64S => float!(TruncIntOp, I32, F64, false, true),
            I32TruncF64U => float!(TruncIntOp, I32, F64, false, false),
            I64ExtendI32S => opcode!(I64ExtendI32(true)),
            I64ExtendI32U => opcode!(I64ExtendI32(false)),
            I64TruncF32S => float!(TruncIntOp, I64, F32, false, true),
            I64TruncF32U => float!(TruncIntOp, I64, F32, false, false),
            I64TruncF64S => float!(TruncIntOp, I64, F64, false, true),
            I64TruncF64U => float!(TruncIntOp, I64, F64, false, false),
            F32ConvertI32S => float!(ConvertIntOp, F32, I32, true),
            F32ConvertI32U => float!(ConvertIntOp, F32, I32, false),
            F32ConvertI64S => float!(ConvertIntOp, F32, I64, true),
            F32ConvertI64U => float!(ConvertIntOp, F32, I64, false),
            F32DemoteF64 => float!(F32DemoteF64),
            F64ConvertI32S => float!(ConvertIntOp, F64, I32, true),
            F64ConvertI32U => float!(ConvertIntOp, F64, I32, false),
            F64ConvertI64S => float!(ConvertIntOp, F64, I64, true),
            F64ConvertI64U => float!(ConvertIntOp, F64, I64, false),
            F64PromoteF32 => float!(F64PromoteF32),
            I32ReinterpretF32 => reinterpret!(I32, F32),
            I64ReinterpretF64 => reinterpret!(I64, F64),
            F32ReinterpretI32 => reinterpret!(F32, I32),
            F64ReinterpretI64 => reinterpret!(F64, I64),
            I32Extend8S => opcode!(I32ExtendS(8)),
            I32Extend16S => opcode!(I32ExtendS(16)),
            I64Extend8S => opcode!(I64ExtendS(8)),
            I64Extend16S => opcode!(I64ExtendS(16)),
            I64Extend32S => opcode!(I64ExtendS(32)),
            I32TruncSatF32S => float!(TruncIntOp, I32, F32, true, true),
            I32TruncSatF32U => float!(TruncIntOp, I32, F32, true, false),
            I32TruncSatF64S => float!(TruncIntOp, I32, F64, true, true),
            I32TruncSatF64U => float!(TruncIntOp, I32, F64, true, false),
            I64TruncSatF32S => float!(TruncIntOp, I64, F32, true, true),
            I64TruncSatF32U => float!(TruncIntOp, I64, F32, true, false),
            I64TruncSatF64S => float!(TruncIntOp, I64, F64, true, true),
            I64TruncSatF64U => float!(TruncIntOp, I64, F64, true, false),

            MemoryFill { mem } => {
                ensure!(*mem == 0, "multi-memory proposal not supported");
                call!(internals_offset + InternalFunc::MemoryFill as u32)
            },
            MemoryCopy { src_mem, dst_mem } => {
                ensure!(*src_mem == 0 && *dst_mem == 0, "multi-memory proposal not supported");
                call!(internals_offset + InternalFunc::MemoryCopy as u32)
            },

            unsupported @ (
                dot!(
                    MemoryInit, DataDrop, TableInit, ElemDrop,
                    TableCopy, TableFill, TableGet, TableSet, TableGrow, TableSize
                )
            ) => bail!("bulk-memory-operations extension not fully supported {unsupported:?}"),

            unsupported @ dot!(MemoryDiscard) => {
                bail!("memory control proposal {unsupported:?}")
            },

            unsupported @ (
                dot!(
                    StructNew, StructNewDefault, StructGet, StructGetS, StructGetU, StructSet,
                    ArrayNew, ArrayNewDefault, ArrayNewFixed, ArrayNewData, ArrayNewElem,
                    ArrayGet, ArrayGetS, ArrayGetU, ArraySet, ArrayLen, ArrayFill, ArrayCopy,
                    ArrayInitData, ArrayInitElem, RefTestNonNull, RefTestNullable, RefCastNonNull, RefCastNullable,
                    BrOnCast, BrOnCastFail, AnyConvertExtern, ExternConvertAny, RefI31, I31GetS, I31GetU
                )
            ) => bail!("garbage collection extension not supported {unsupported:?}"),

            unsupported @ (
                dot!(
                    MemoryAtomicNotify, MemoryAtomicWait32, MemoryAtomicWait64, AtomicFence, I32AtomicLoad,
                    I64AtomicLoad, I32AtomicLoad8U, I32AtomicLoad16U, I64AtomicLoad8U, I64AtomicLoad16U,
                    I64AtomicLoad32U, I32AtomicStore, I64AtomicStore, I32AtomicStore8, I32AtomicStore16,
                    I64AtomicStore8, I64AtomicStore16, I64AtomicStore32, I32AtomicRmwAdd, I64AtomicRmwAdd,
                    I32AtomicRmw8AddU, I32AtomicRmw16AddU, I64AtomicRmw8AddU, I64AtomicRmw16AddU, I64AtomicRmw32AddU,
                    I32AtomicRmwSub, I64AtomicRmwSub, I32AtomicRmw8SubU, I32AtomicRmw16SubU, I64AtomicRmw8SubU,
                    I64AtomicRmw16SubU, I64AtomicRmw32SubU, I32AtomicRmwAnd, I64AtomicRmwAnd, I32AtomicRmw8AndU,
                    I32AtomicRmw16AndU, I64AtomicRmw8AndU, I64AtomicRmw16AndU, I64AtomicRmw32AndU, I32AtomicRmwOr,
                    I64AtomicRmwOr, I32AtomicRmw8OrU, I32AtomicRmw16OrU, I64AtomicRmw8OrU, I64AtomicRmw16OrU,
                    I64AtomicRmw32OrU, I32AtomicRmwXor, I64AtomicRmwXor, I32AtomicRmw8XorU, I32AtomicRmw16XorU,
                    I64AtomicRmw8XorU, I64AtomicRmw16XorU, I64AtomicRmw32XorU, I32AtomicRmwXchg, I64AtomicRmwXchg,
                    I32AtomicRmw8XchgU, I32AtomicRmw16XchgU, I64AtomicRmw8XchgU, I64AtomicRmw16XchgU,
                    I64AtomicRmw32XchgU, I32AtomicRmwCmpxchg, I64AtomicRmwCmpxchg, I32AtomicRmw8CmpxchgU,
                    I32AtomicRmw16CmpxchgU, I64AtomicRmw8CmpxchgU, I64AtomicRmw16CmpxchgU, I64AtomicRmw32CmpxchgU
                )
            ) => bail!("threads extension not supported {unsupported:?}"),

            unsupported @ (
                dot!(
                    V128Load, V128Load8x8S, V128Load8x8U, V128Load16x4S, V128Load16x4U, V128Load32x2S, V128Load32x2U,
                    V128Load8Splat, V128Load16Splat, V128Load32Splat, V128Load64Splat, V128Load32Zero, V128Load64Zero,
                    V128Store, V128Load8Lane, V128Load16Lane, V128Load32Lane, V128Load64Lane, V128Store8Lane,
                    V128Store16Lane, V128Store32Lane, V128Store64Lane, V128Const,
                    I8x16Shuffle, I8x16ExtractLaneS, I8x16ExtractLaneU, I8x16ReplaceLane, I16x8ExtractLaneS,
                    I16x8ExtractLaneU, I16x8ReplaceLane, I32x4ExtractLane, I32x4ReplaceLane, I64x2ExtractLane,
                    I64x2ReplaceLane, F32x4ExtractLane, F32x4ReplaceLane, F64x2ExtractLane, F64x2ReplaceLane,
                    I8x16Swizzle, I8x16Splat, I16x8Splat, I32x4Splat, I64x2Splat, F32x4Splat, F64x2Splat, I8x16Eq,
                    I8x16Ne, I8x16LtS, I8x16LtU, I8x16GtS, I8x16GtU, I8x16LeS, I8x16LeU, I8x16GeS, I8x16GeU, I16x8Eq,
                    I16x8Ne, I16x8LtS, I16x8LtU, I16x8GtS, I16x8GtU, I16x8LeS, I16x8LeU, I16x8GeS, I16x8GeU, I32x4Eq,
                    I32x4Ne, I32x4LtS, I32x4LtU, I32x4GtS, I32x4GtU, I32x4LeS, I32x4LeU, I32x4GeS, I32x4GeU, I64x2Eq,
                    I64x2Ne, I64x2LtS, I64x2GtS, I64x2LeS, I64x2GeS,
                    F32x4Eq, F32x4Ne, F32x4Lt, F32x4Gt, F32x4Le, F32x4Ge,
                    F64x2Eq, F64x2Ne, F64x2Lt, F64x2Gt, F64x2Le, F64x2Ge,
                    V128Not, V128And, V128AndNot, V128Or, V128Xor, V128Bitselect, V128AnyTrue,
                    I8x16Abs, I8x16Neg, I8x16Popcnt, I8x16AllTrue, I8x16Bitmask, I8x16NarrowI16x8S, I8x16NarrowI16x8U,
                    I8x16Shl, I8x16ShrS, I8x16ShrU, I8x16Add, I8x16AddSatS, I8x16AddSatU, I8x16Sub, I8x16SubSatS,
                    I8x16SubSatU, I8x16MinS, I8x16MinU, I8x16MaxS, I8x16MaxU, I8x16AvgrU,
                    I16x8ExtAddPairwiseI8x16S, I16x8ExtAddPairwiseI8x16U, I16x8Abs, I16x8Neg, I16x8Q15MulrSatS,
                    I16x8AllTrue, I16x8Bitmask, I16x8NarrowI32x4S, I16x8NarrowI32x4U, I16x8ExtendLowI8x16S,
                    I16x8ExtendHighI8x16S, I16x8ExtendLowI8x16U, I16x8ExtendHighI8x16U, I16x8Shl, I16x8ShrS, I16x8ShrU,
                    I16x8Add, I16x8AddSatS, I16x8AddSatU, I16x8Sub, I16x8SubSatS, I16x8SubSatU, I16x8Mul, I16x8MinS,
                    I16x8MinU, I16x8MaxS, I16x8MaxU, I16x8AvgrU, I16x8ExtMulLowI8x16S,
                    I16x8ExtMulHighI8x16S, I16x8ExtMulLowI8x16U, I16x8ExtMulHighI8x16U, I32x4ExtAddPairwiseI16x8S,
                    I32x4ExtAddPairwiseI16x8U, I32x4Abs, I32x4Neg, I32x4AllTrue, I32x4Bitmask, I32x4ExtendLowI16x8S,
                    I32x4ExtendHighI16x8S, I32x4ExtendLowI16x8U, I32x4ExtendHighI16x8U, I32x4Shl, I32x4ShrS, I32x4ShrU,
                    I32x4Add, I32x4Sub, I32x4Mul, I32x4MinS, I32x4MinU, I32x4MaxS, I32x4MaxU, I32x4DotI16x8S,
                    I32x4ExtMulLowI16x8S, I32x4ExtMulHighI16x8S, I32x4ExtMulLowI16x8U, I32x4ExtMulHighI16x8U, I64x2Abs,
                    I64x2Neg, I64x2AllTrue, I64x2Bitmask, I64x2ExtendLowI32x4S, I64x2ExtendHighI32x4S,
                    I64x2ExtendLowI32x4U, I64x2ExtendHighI32x4U, I64x2Shl, I64x2ShrS, I64x2ShrU, I64x2Add, I64x2Sub,
                    I64x2Mul, I64x2ExtMulLowI32x4S, I64x2ExtMulHighI32x4S, I64x2ExtMulLowI32x4U, I64x2ExtMulHighI32x4U,
                    F32x4Ceil, F32x4Floor, F32x4Trunc, F32x4Nearest, F32x4Abs, F32x4Neg, F32x4Sqrt, F32x4Add, F32x4Sub,
                    F32x4Mul, F32x4Div, F32x4Min, F32x4Max, F32x4PMin, F32x4PMax, F64x2Ceil, F64x2Floor, F64x2Trunc,
                    F64x2Nearest, F64x2Abs, F64x2Neg, F64x2Sqrt, F64x2Add, F64x2Sub, F64x2Mul, F64x2Div, F64x2Min,
                    F64x2Max, F64x2PMin, F64x2PMax, I32x4TruncSatF32x4S, I32x4TruncSatF32x4U, F32x4ConvertI32x4S,
                    F32x4ConvertI32x4U, I32x4TruncSatF64x2SZero, I32x4TruncSatF64x2UZero, F64x2ConvertLowI32x4S,
                    F64x2ConvertLowI32x4U, F32x4DemoteF64x2Zero, F64x2PromoteLowF32x4, I8x16RelaxedSwizzle,
                    I32x4RelaxedTruncF32x4S, I32x4RelaxedTruncF32x4U, I32x4RelaxedTruncF64x2SZero,
                    I32x4RelaxedTruncF64x2UZero, F32x4RelaxedMadd, F32x4RelaxedNmadd, F64x2RelaxedMadd,
                    F64x2RelaxedNmadd, I8x16RelaxedLaneselect, I16x8RelaxedLaneselect, I32x4RelaxedLaneselect,
                    I64x2RelaxedLaneselect, F32x4RelaxedMin, F32x4RelaxedMax, F64x2RelaxedMin, F64x2RelaxedMax,
                    I16x8RelaxedQ15mulrS, I16x8RelaxedDotI8x16I7x16S, I32x4RelaxedDotI8x16I7x16AddS
                )
            ) => bail!("SIMD extension not supported {unsupported:?}"),
            // `wasmparser::Operator` is marked `non_exhaustive`, so we must
            // include a wildcard arm even though we handle all known variants.
            // If a new variant appears that we don't explicitly map yet, panic
            // so that it is noticed and added with a proper opcode.
            _ => bail!("reached unsupported opcode {op:?}"),
        };
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Pins the on-disk byte format that `Machine::serialize_binary` /
    /// `Machine::new_from_wavm` produce for the WAVM replay binary. Bincode 1.x
    /// (the workspace pin) encodes enum variants by their declaration-order
    /// discriminant as little-endian `u32`, so reordering `Opcode` variants
    /// would silently shift every byte position in every committed `.wavm.br`
    /// file on disk. This test fires at CI time if a pinned variant shifts.
    #[test]
    fn opcode_bincode_discriminants_are_pinned() {
        let cases: &[(Opcode, u32, &str)] = &[
            (Opcode::Unreachable, 0, "Unreachable"),
            (Opcode::Nop, 1, "Nop"),
            (Opcode::Return, 2, "Return"),
            (Opcode::Call, 3, "Call"),
            (Opcode::CallIndirect, 4, "CallIndirect"),
            (Opcode::HaltAndSetFinished, 47, "HaltAndSetFinished"),
            (Opcode::NewCoThread, 48, "NewCoThread"),
            (Opcode::GetParentChainInput, 52, "GetParentChainInput"),
            (Opcode::HaltAndSetYielded, 53, "HaltAndSetYielded"),
        ];
        for (op, expected_disc, label) in cases {
            let bytes = bincode::serialize(op).unwrap();
            let expected: Vec<u8> = expected_disc.to_le_bytes().to_vec();
            assert_eq!(
                bytes, expected,
                "Opcode::{label} bincode discriminant shifted — reordering the \
                 Opcode enum breaks every committed `.wavm.br` replay binary",
            );
        }
    }

    /// Sanity-check that bincode round-trips mixed variant shapes (unit, tuple,
    /// struct). Guards against accidental field-order changes inside a struct
    /// variant, which would also shift on-disk bytes.
    #[test]
    fn opcode_bincode_round_trips_mixed_shapes() {
        let samples = vec![
            Opcode::Unreachable,
            Opcode::Return,
            Opcode::MemoryLoad {
                ty: ArbValueType::I32,
                bytes: 4,
                signed: false,
            },
            Opcode::IRelOp(IntegerValType::I32, IRelOpType::Eq, false),
        ];
        for op in &samples {
            let bytes = bincode::serialize(op).unwrap();
            let decoded: Opcode = bincode::deserialize(&bytes).unwrap();
            assert_eq!(*op, decoded, "round-trip failed for {op:?}");
        }
    }
}
