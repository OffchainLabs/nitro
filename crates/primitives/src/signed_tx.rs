// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use alloc::vec::Vec;
use core::{
    hash::{Hash, Hasher},
    mem::size_of,
    ops::Deref,
};

use alloy_consensus::{
    SignableTransaction, Transaction as ConsensusTx, TxLegacy, TxType, Typed2718,
    transaction::{RlpEcdsaDecodableTx, RlpEcdsaEncodableTx, SignerRecoverable, TxHashRef},
};
use alloy_eips::eip2718::{Decodable2718, Eip2718Error, Eip2718Result, Encodable2718, IsTyped2718};
use alloy_primitives::{Address, B256, Bytes, Signature, TxHash, TxKind, U256, keccak256};
use alloy_rlp::{Decodable, Encodable};
use reth_primitives_traits::{
    InMemorySize,
    crypto::secp256k1::{recover_signer, recover_signer_unchecked},
    transaction::signed::RecoveryError,
};

use crate::{
    geth_decode::GethDecoded,
    tx_types::{
        ArbContractTx, ArbDepositTx, ArbInternalTx, ArbRetryTx, ArbSubmitRetryableTx, ArbTxType,
        ArbUnsignedTx,
    },
};

const SUBMIT_RETRYABLE_SIGNATURE: &str = "submitRetryable(bytes32,uint256,uint256,uint256,uint256,uint64,uint256,address,address,address,bytes)";

/// Internal ArbOS address used as sender for internal transactions.
const ARBOS_ADDRESS: Address =
    alloy_primitives::address!("00000000000000000000000000000000000A4B05");

/// Retryable precompile address (0x6e).
const RETRYABLE_ADDRESS: Address =
    alloy_primitives::address!("000000000000000000000000000000000000006e");

/// Wraps all supported transaction types (standard Ethereum + Arbitrum-specific).
#[derive(Clone, Debug, Eq, PartialEq)]
pub enum ArbTypedTransaction {
    Deposit(ArbDepositTx),
    Unsigned(ArbUnsignedTx),
    Contract(ArbContractTx),
    Retry(ArbRetryTx),
    SubmitRetryable(ArbSubmitRetryableTx),
    Internal(ArbInternalTx),

    Legacy(TxLegacy),
    Eip2930(alloy_consensus::TxEip2930),
    Eip1559(alloy_consensus::TxEip1559),
    Eip4844(alloy_consensus::TxEip4844),
    Eip7702(alloy_consensus::TxEip7702),
}

/// Discriminant for transaction type classification.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ArbTxTypeLocal {
    Deposit,
    Unsigned,
    Contract,
    Retry,
    SubmitRetryable,
    Internal,
    Legacy,
    Eip2930,
    Eip1559,
    Eip4844,
    Eip7702,
}

impl ArbTxTypeLocal {
    /// Convert to the EIP-2718 type byte.
    pub fn as_u8(self) -> u8 {
        match self {
            Self::Legacy => 0x00,
            Self::Eip2930 => 0x01,
            Self::Eip1559 => 0x02,
            Self::Eip4844 => 0x03,
            Self::Eip7702 => 0x04,
            Self::Deposit => ArbTxType::ArbitrumDepositTx.as_u8(),
            Self::Unsigned => ArbTxType::ArbitrumUnsignedTx.as_u8(),
            Self::Contract => ArbTxType::ArbitrumContractTx.as_u8(),
            Self::Retry => ArbTxType::ArbitrumRetryTx.as_u8(),
            Self::SubmitRetryable => ArbTxType::ArbitrumSubmitRetryableTx.as_u8(),
            Self::Internal => ArbTxType::ArbitrumInternalTx.as_u8(),
        }
    }
}

impl Typed2718 for ArbTxTypeLocal {
    fn is_legacy(&self) -> bool {
        matches!(self, Self::Legacy)
    }

    fn ty(&self) -> u8 {
        self.as_u8()
    }
}

impl alloy_consensus::TransactionEnvelope for ArbTransactionSigned {
    type TxType = ArbTxTypeLocal;

    fn tx_type(&self) -> Self::TxType {
        match &self.transaction {
            ArbTypedTransaction::Legacy(_) => ArbTxTypeLocal::Legacy,
            ArbTypedTransaction::Eip2930(_) => ArbTxTypeLocal::Eip2930,
            ArbTypedTransaction::Eip1559(_) => ArbTxTypeLocal::Eip1559,
            ArbTypedTransaction::Eip4844(_) => ArbTxTypeLocal::Eip4844,
            ArbTypedTransaction::Eip7702(_) => ArbTxTypeLocal::Eip7702,
            ArbTypedTransaction::Deposit(_) => ArbTxTypeLocal::Deposit,
            ArbTypedTransaction::Unsigned(_) => ArbTxTypeLocal::Unsigned,
            ArbTypedTransaction::Contract(_) => ArbTxTypeLocal::Contract,
            ArbTypedTransaction::Retry(_) => ArbTxTypeLocal::Retry,
            ArbTypedTransaction::SubmitRetryable(_) => ArbTxTypeLocal::SubmitRetryable,
            ArbTypedTransaction::Internal(_) => ArbTxTypeLocal::Internal,
        }
    }
}

/// Signed Arbitrum transaction with lazy hash caching.
#[derive(Clone, Debug, Eq)]
pub struct ArbTransactionSigned {
    hash: reth_primitives_traits::sync::OnceLock<TxHash>,
    signature: Signature,
    transaction: ArbTypedTransaction,
    input_cache: reth_primitives_traits::sync::OnceLock<Bytes>,
    sender_cache: reth_primitives_traits::sync::OnceLock<Address>,
    /// Cached poster calldata units, packed as `(level as u64) << 56 | (units &
    /// 0x00FF_FFFF_FFFF_FFFF)`. Brotli compression level is stable across a block, so this
    /// cache avoids repeated brotli compression of the same tx bytes within that block.
    poster_units_cache: reth_primitives_traits::sync::OnceLock<u64>,
    original_encoding: Option<Box<OriginalEncoding>>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
struct OriginalEncoding {
    encoded_2718: Bytes,
    signature_hash: Option<B256>,
}

impl Deref for ArbTransactionSigned {
    type Target = ArbTypedTransaction;
    fn deref(&self) -> &Self::Target {
        &self.transaction
    }
}

impl ArbTransactionSigned {
    pub fn new(transaction: ArbTypedTransaction, signature: Signature, hash: B256) -> Self {
        Self {
            hash: hash.into(),
            signature,
            transaction,
            input_cache: Default::default(),
            sender_cache: Default::default(),
            poster_units_cache: Default::default(),
            original_encoding: None,
        }
    }

    pub fn new_unhashed(transaction: ArbTypedTransaction, signature: Signature) -> Self {
        Self {
            hash: Default::default(),
            signature,
            transaction,
            input_cache: Default::default(),
            sender_cache: Default::default(),
            poster_units_cache: Default::default(),
            original_encoding: None,
        }
    }

    /// Construct from a signed Ethereum envelope (standard tx types only).
    pub fn from_envelope(
        envelope: alloy_consensus::EthereumTxEnvelope<alloy_consensus::TxEip4844>,
    ) -> Self {
        use alloy_consensus::EthereumTxEnvelope;
        match envelope {
            EthereumTxEnvelope::Legacy(signed) => {
                let (tx, sig, hash) = signed.into_parts();
                Self::new(ArbTypedTransaction::Legacy(tx), sig, hash)
            }
            EthereumTxEnvelope::Eip2930(signed) => {
                let (tx, sig, hash) = signed.into_parts();
                Self::new(ArbTypedTransaction::Eip2930(tx), sig, hash)
            }
            EthereumTxEnvelope::Eip1559(signed) => {
                let (tx, sig, hash) = signed.into_parts();
                Self::new(ArbTypedTransaction::Eip1559(tx), sig, hash)
            }
            EthereumTxEnvelope::Eip4844(signed) => {
                let (tx, sig, hash) = signed.into_parts();
                Self::new(ArbTypedTransaction::Eip4844(tx), sig, hash)
            }
            EthereumTxEnvelope::Eip7702(signed) => {
                let (tx, sig, hash) = signed.into_parts();
                Self::new(ArbTypedTransaction::Eip7702(tx), sig, hash)
            }
        }
    }

    pub const fn signature(&self) -> &Signature {
        &self.signature
    }

    /// Returns the inner typed transaction.
    pub fn inner(&self) -> &ArbTypedTransaction {
        &self.transaction
    }

    pub const fn tx_type(&self) -> ArbTxTypeLocal {
        match &self.transaction {
            ArbTypedTransaction::Deposit(_) => ArbTxTypeLocal::Deposit,
            ArbTypedTransaction::Unsigned(_) => ArbTxTypeLocal::Unsigned,
            ArbTypedTransaction::Contract(_) => ArbTxTypeLocal::Contract,
            ArbTypedTransaction::Retry(_) => ArbTxTypeLocal::Retry,
            ArbTypedTransaction::SubmitRetryable(_) => ArbTxTypeLocal::SubmitRetryable,
            ArbTypedTransaction::Internal(_) => ArbTxTypeLocal::Internal,
            ArbTypedTransaction::Legacy(_) => ArbTxTypeLocal::Legacy,
            ArbTypedTransaction::Eip2930(_) => ArbTxTypeLocal::Eip2930,
            ArbTypedTransaction::Eip1559(_) => ArbTxTypeLocal::Eip1559,
            ArbTypedTransaction::Eip4844(_) => ArbTxTypeLocal::Eip4844,
            ArbTypedTransaction::Eip7702(_) => ArbTxTypeLocal::Eip7702,
        }
    }

    fn compute_hash(&self) -> B256 {
        keccak256(self.encoded_2718())
    }

    fn zero_sig() -> Signature {
        Signature::new(U256::ZERO, U256::ZERO, false)
    }

    /// Returns the cached poster calldata units for the given brotli compression level,
    /// computing them via `compute` on first call. The cache is valid for a single level
    /// — if called with a different level, returns the freshly computed value without
    /// updating the cache (callers should avoid mixing levels per-tx).
    pub fn poster_units_cached<F: FnOnce() -> u64>(&self, level: u64, compute: F) -> u64 {
        if let Some(&entry) = self.poster_units_cache.get() {
            let (cached_level, cached_units) = unpack_poster_units(entry);
            if cached_level == level {
                return cached_units;
            }
            return compute();
        }
        let units = compute();
        let _ = self.poster_units_cache.set(pack_poster_units(level, units));
        units
    }
}

#[inline]
fn pack_poster_units(level: u64, units: u64) -> u64 {
    ((level & 0xFF) << 56) | (units & 0x00FF_FFFF_FFFF_FFFF)
}

#[inline]
fn unpack_poster_units(packed: u64) -> (u64, u64) {
    let level = (packed >> 56) & 0xFF;
    let units = packed & 0x00FF_FFFF_FFFF_FFFF;
    (level, units)
}

// ---------------------------------------------------------------------------
// Hash / PartialEq — identity by tx hash
// ---------------------------------------------------------------------------

impl Hash for ArbTransactionSigned {
    fn hash<H: Hasher>(&self, state: &mut H) {
        self.tx_hash().hash(state)
    }
}

impl PartialEq for ArbTransactionSigned {
    fn eq(&self, other: &Self) -> bool {
        self.tx_hash() == other.tx_hash()
    }
}

impl InMemorySize for ArbTransactionSigned {
    fn size(&self) -> usize {
        size_of::<TxHash>() + size_of::<Signature>() + self.transaction.size()
    }
}

/// Fields are listed exhaustively so a new one fails to compile until it is counted or ignored.
impl InMemorySize for ArbTypedTransaction {
    fn size(&self) -> usize {
        match self {
            Self::Deposit(ArbDepositTx {
                chain_id: _,
                l1_request_id: _,
                from: _,
                to: _,
                value: _,
            }) => size_of::<ArbDepositTx>(),
            Self::Unsigned(ArbUnsignedTx {
                chain_id: _,
                from: _,
                nonce: _,
                gas_fee_cap: _,
                gas: _,
                to: _,
                value: _,
                data,
            }) => size_of::<ArbUnsignedTx>() + data.len(),
            Self::Contract(ArbContractTx {
                chain_id: _,
                request_id: _,
                from: _,
                gas_fee_cap: _,
                gas: _,
                to: _,
                value: _,
                data,
            }) => size_of::<ArbContractTx>() + data.len(),
            Self::Retry(ArbRetryTx {
                chain_id: _,
                nonce: _,
                from: _,
                gas_fee_cap: _,
                gas: _,
                to: _,
                value: _,
                data,
                ticket_id: _,
                refund_to: _,
                max_refund: _,
                submission_fee_refund: _,
            }) => size_of::<ArbRetryTx>() + data.len(),
            Self::SubmitRetryable(ArbSubmitRetryableTx {
                chain_id: _,
                request_id: _,
                from: _,
                l1_base_fee: _,
                deposit_value: _,
                gas_fee_cap: _,
                gas: _,
                retry_to: _,
                retry_value: _,
                beneficiary: _,
                max_submission_fee: _,
                fee_refund_addr: _,
                retry_data,
            }) => size_of::<ArbSubmitRetryableTx>() + retry_data.len(),
            Self::Internal(ArbInternalTx { chain_id: _, data }) => {
                size_of::<ArbInternalTx>() + data.len()
            }
            Self::Legacy(tx) => tx.size(),
            Self::Eip2930(tx) => tx.size(),
            Self::Eip1559(tx) => tx.size(),
            Self::Eip4844(tx) => tx.size(),
            Self::Eip7702(tx) => tx.size(),
        }
    }
}

// ---------------------------------------------------------------------------
// TxHashRef — lazy hash initialization
// ---------------------------------------------------------------------------

impl TxHashRef for ArbTransactionSigned {
    fn tx_hash(&self) -> &TxHash {
        self.hash.get_or_init(|| self.compute_hash())
    }
}

// ---------------------------------------------------------------------------
// SignerRecoverable
// ---------------------------------------------------------------------------

impl ArbTransactionSigned {
    fn recover_signer_inner(&self, strict: bool) -> Result<Address, RecoveryError> {
        if let Some(original) = &self.original_encoding {
            let Some(signature_hash) = original.signature_hash else {
                return Err(RecoveryError::new());
            };
            return if strict {
                recover_signer(&self.signature, signature_hash)
            } else {
                recover_signer_unchecked(&self.signature, signature_hash)
            };
        }
        match &self.transaction {
            ArbTypedTransaction::Deposit(tx) => Ok(tx.from),
            ArbTypedTransaction::Unsigned(tx) => Ok(tx.from),
            ArbTypedTransaction::Contract(tx) => Ok(tx.from),
            ArbTypedTransaction::Retry(tx) => Ok(tx.from),
            ArbTypedTransaction::SubmitRetryable(tx) => Ok(tx.from),
            ArbTypedTransaction::Internal(_) => Ok(ARBOS_ADDRESS),
            ArbTypedTransaction::Legacy(tx) => {
                let mut buf = Vec::new();
                tx.encode_for_signing(&mut buf);
                if strict {
                    recover_signer(&self.signature, keccak256(&buf))
                } else {
                    recover_signer_unchecked(&self.signature, keccak256(&buf))
                }
            }
            ArbTypedTransaction::Eip2930(tx) => {
                let mut buf = Vec::new();
                tx.encode_for_signing(&mut buf);
                if strict {
                    recover_signer(&self.signature, keccak256(&buf))
                } else {
                    recover_signer_unchecked(&self.signature, keccak256(&buf))
                }
            }
            ArbTypedTransaction::Eip1559(tx) => {
                let mut buf = Vec::new();
                tx.encode_for_signing(&mut buf);
                if strict {
                    recover_signer(&self.signature, keccak256(&buf))
                } else {
                    recover_signer_unchecked(&self.signature, keccak256(&buf))
                }
            }
            ArbTypedTransaction::Eip4844(tx) => {
                let mut buf = Vec::new();
                tx.encode_for_signing(&mut buf);
                if strict {
                    recover_signer(&self.signature, keccak256(&buf))
                } else {
                    recover_signer_unchecked(&self.signature, keccak256(&buf))
                }
            }
            ArbTypedTransaction::Eip7702(tx) => {
                let mut buf = Vec::new();
                tx.encode_for_signing(&mut buf);
                if strict {
                    recover_signer(&self.signature, keccak256(&buf))
                } else {
                    recover_signer_unchecked(&self.signature, keccak256(&buf))
                }
            }
        }
    }
}

impl SignerRecoverable for ArbTransactionSigned {
    fn recover_signer(&self) -> Result<Address, RecoveryError> {
        if let Some(addr) = self.sender_cache.get() {
            return Ok(*addr);
        }
        let addr = self.recover_signer_inner(true)?;
        let _ = self.sender_cache.set(addr);
        Ok(addr)
    }

    fn recover_signer_unchecked(&self) -> Result<Address, RecoveryError> {
        if let Some(addr) = self.sender_cache.get() {
            return Ok(*addr);
        }
        let addr = self.recover_signer_inner(false)?;
        let _ = self.sender_cache.set(addr);
        Ok(addr)
    }
}

// ---------------------------------------------------------------------------
// Typed2718
// ---------------------------------------------------------------------------

impl Typed2718 for ArbTransactionSigned {
    fn is_legacy(&self) -> bool {
        matches!(self.transaction, ArbTypedTransaction::Legacy(_))
    }

    fn ty(&self) -> u8 {
        match &self.transaction {
            ArbTypedTransaction::Legacy(_) => 0u8,
            ArbTypedTransaction::Deposit(_) => ArbTxType::ArbitrumDepositTx.as_u8(),
            ArbTypedTransaction::Unsigned(_) => ArbTxType::ArbitrumUnsignedTx.as_u8(),
            ArbTypedTransaction::Contract(_) => ArbTxType::ArbitrumContractTx.as_u8(),
            ArbTypedTransaction::Retry(_) => ArbTxType::ArbitrumRetryTx.as_u8(),
            ArbTypedTransaction::SubmitRetryable(_) => ArbTxType::ArbitrumSubmitRetryableTx.as_u8(),
            ArbTypedTransaction::Internal(_) => ArbTxType::ArbitrumInternalTx.as_u8(),
            ArbTypedTransaction::Eip2930(_) => 0x01,
            ArbTypedTransaction::Eip1559(_) => 0x02,
            ArbTypedTransaction::Eip4844(_) => 0x03,
            ArbTypedTransaction::Eip7702(_) => 0x04,
        }
    }
}

// ---------------------------------------------------------------------------
// IsTyped2718
// ---------------------------------------------------------------------------

impl IsTyped2718 for ArbTransactionSigned {
    fn is_type(type_id: u8) -> bool {
        // Standard Ethereum types.
        matches!(type_id, 0x01..=0x04) || ArbTxType::from_u8(type_id).is_some()
    }
}

// ---------------------------------------------------------------------------
// Encodable2718
// ---------------------------------------------------------------------------

impl Encodable2718 for ArbTransactionSigned {
    fn type_flag(&self) -> Option<u8> {
        if self.is_legacy() {
            None
        } else {
            Some(self.ty())
        }
    }

    fn encode_2718_len(&self) -> usize {
        if let Some(original) = &self.original_encoding {
            return original.encoded_2718.len();
        }
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.eip2718_encoded_length(&self.signature),
            ArbTypedTransaction::Deposit(tx) => tx.length() + 1,
            ArbTypedTransaction::Unsigned(tx) => tx.length() + 1,
            ArbTypedTransaction::Contract(tx) => tx.length() + 1,
            ArbTypedTransaction::Retry(tx) => tx.length() + 1,
            ArbTypedTransaction::SubmitRetryable(tx) => tx.length() + 1,
            ArbTypedTransaction::Internal(tx) => tx.length() + 1,
            ArbTypedTransaction::Eip2930(tx) => tx.eip2718_encoded_length(&self.signature),
            ArbTypedTransaction::Eip1559(tx) => tx.eip2718_encoded_length(&self.signature),
            ArbTypedTransaction::Eip4844(tx) => tx.eip2718_encoded_length(&self.signature),
            ArbTypedTransaction::Eip7702(tx) => tx.eip2718_encoded_length(&self.signature),
        }
    }

    fn encode_2718(&self, out: &mut dyn alloy_rlp::bytes::BufMut) {
        if let Some(original) = &self.original_encoding {
            out.put_slice(&original.encoded_2718);
            return;
        }
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.eip2718_encode(&self.signature, out),
            ArbTypedTransaction::Deposit(tx) => {
                out.put_u8(ArbTxType::ArbitrumDepositTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::Unsigned(tx) => {
                out.put_u8(ArbTxType::ArbitrumUnsignedTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::Contract(tx) => {
                out.put_u8(ArbTxType::ArbitrumContractTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::Retry(tx) => {
                out.put_u8(ArbTxType::ArbitrumRetryTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::SubmitRetryable(tx) => {
                out.put_u8(ArbTxType::ArbitrumSubmitRetryableTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::Internal(tx) => {
                out.put_u8(ArbTxType::ArbitrumInternalTx.as_u8());
                tx.encode(out);
            }
            ArbTypedTransaction::Eip2930(tx) => tx.eip2718_encode(&self.signature, out),
            ArbTypedTransaction::Eip1559(tx) => tx.eip2718_encode(&self.signature, out),
            ArbTypedTransaction::Eip4844(tx) => tx.eip2718_encode(&self.signature, out),
            ArbTypedTransaction::Eip7702(tx) => tx.eip2718_encode(&self.signature, out),
        }
    }
}

// ---------------------------------------------------------------------------
// Decodable2718
// ---------------------------------------------------------------------------

impl Decodable2718 for ArbTransactionSigned {
    fn typed_decode(ty: u8, buf: &mut &[u8]) -> Eip2718Result<Self> {
        // Try Arbitrum-specific types first.
        if let Some(kind) = ArbTxType::from_u8(ty) {
            return Ok(match kind {
                ArbTxType::ArbitrumDepositTx => {
                    let tx = ArbDepositTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::Deposit(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumUnsignedTx => {
                    let tx = ArbUnsignedTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::Unsigned(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumContractTx => {
                    let tx = ArbContractTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::Contract(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumRetryTx => {
                    let tx = ArbRetryTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::Retry(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumSubmitRetryableTx => {
                    let tx = ArbSubmitRetryableTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::SubmitRetryable(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumInternalTx => {
                    let tx = ArbInternalTx::decode(buf)?;
                    Self::new_unhashed(ArbTypedTransaction::Internal(tx), Self::zero_sig())
                }
                ArbTxType::ArbitrumLegacyTx => return Err(Eip2718Error::UnexpectedType(0x78)),
            });
        }

        // Standard Ethereum typed transactions.
        match TxType::try_from(ty).map_err(|_| Eip2718Error::UnexpectedType(ty))? {
            TxType::Legacy => Err(Eip2718Error::UnexpectedType(0)),
            TxType::Eip2930 => Self::decode_signed(ty, buf, ArbTypedTransaction::Eip2930),
            TxType::Eip1559 => Self::decode_signed(ty, buf, ArbTypedTransaction::Eip1559),
            TxType::Eip4844 => {
                let (tx, sig) = alloy_consensus::TxEip4844::rlp_decode_with_signature(buf)?;
                Ok(Self::new_unhashed(ArbTypedTransaction::Eip4844(tx), sig))
            }
            TxType::Eip7702 => Self::decode_signed(ty, buf, ArbTypedTransaction::Eip7702),
        }
    }

    fn fallback_decode(buf: &mut &[u8]) -> Eip2718Result<Self> {
        Self::decode_signed(TxType::Legacy as u8, buf, ArbTypedTransaction::Legacy)
    }
}

impl ArbTransactionSigned {
    fn decode_signed<T: RlpEcdsaDecodableTx + ConsensusTx>(
        transaction_type: u8,
        buf: &mut &[u8],
        wrap: fn(T) -> ArbTypedTransaction,
    ) -> Eip2718Result<Self> {
        let mut attempt = *buf;
        match T::rlp_decode_with_signature(&mut attempt) {
            Ok((transaction, signature)) => {
                *buf = attempt;
                Ok(Self::new_unhashed(wrap(transaction), signature))
            }
            Err(err) => Self::decode_geth_only(transaction_type, buf, wrap).map_err(|_| err.into()),
        }
    }

    fn decode_geth_only<T: RlpEcdsaDecodableTx + ConsensusTx>(
        transaction_type: u8,
        buf: &mut &[u8],
        wrap: fn(T) -> ArbTypedTransaction,
    ) -> alloy_rlp::Result<Self> {
        let decoded = GethDecoded::decode(transaction_type, buf)?;
        let (transaction, signature) =
            T::rlp_decode_with_signature(&mut decoded.alloy_list.as_slice())?;
        let original_encoding = OriginalEncoding {
            encoded_2718: decoded.encoded_2718(),
            signature_hash: decoded.signature_hash(transaction.chain_id()),
        };
        let mut signed = Self::new_unhashed(wrap(transaction), signature);
        signed.original_encoding = Some(Box::new(original_encoding));
        Ok(signed)
    }
}

// ---------------------------------------------------------------------------
// Encodable / Decodable (RLP network encoding)
// ---------------------------------------------------------------------------

impl Encodable for ArbTransactionSigned {
    fn encode(&self, out: &mut dyn alloy_rlp::bytes::BufMut) {
        self.network_encode(out);
    }
    fn length(&self) -> usize {
        let mut payload_length = self.encode_2718_len();
        if !self.is_legacy() {
            payload_length += alloy_rlp::Header {
                list: false,
                payload_length,
            }
            .length();
        }
        payload_length
    }
}

impl Decodable for ArbTransactionSigned {
    fn decode(buf: &mut &[u8]) -> alloy_rlp::Result<Self> {
        Self::network_decode(buf).map_err(Into::into)
    }
}

// ---------------------------------------------------------------------------
// Transaction (alloy_consensus::Transaction)
// ---------------------------------------------------------------------------

impl ConsensusTx for ArbTransactionSigned {
    fn chain_id(&self) -> Option<u64> {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.chain_id,
            ArbTypedTransaction::Deposit(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::Unsigned(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::Contract(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::Retry(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::SubmitRetryable(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::Internal(tx) => Some(tx.chain_id.to::<u64>()),
            ArbTypedTransaction::Eip2930(tx) => Some(tx.chain_id),
            ArbTypedTransaction::Eip1559(tx) => Some(tx.chain_id),
            ArbTypedTransaction::Eip4844(tx) => Some(tx.chain_id),
            ArbTypedTransaction::Eip7702(tx) => Some(tx.chain_id),
        }
    }

    fn nonce(&self) -> u64 {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.nonce,
            ArbTypedTransaction::Deposit(_) => 0,
            ArbTypedTransaction::Unsigned(tx) => tx.nonce,
            ArbTypedTransaction::Contract(_) => 0,
            ArbTypedTransaction::Retry(tx) => tx.nonce,
            ArbTypedTransaction::SubmitRetryable(_) => 0,
            ArbTypedTransaction::Internal(_) => 0,
            ArbTypedTransaction::Eip2930(tx) => tx.nonce,
            ArbTypedTransaction::Eip1559(tx) => tx.nonce,
            ArbTypedTransaction::Eip4844(tx) => tx.nonce,
            ArbTypedTransaction::Eip7702(tx) => tx.nonce,
        }
    }

    fn gas_limit(&self) -> u64 {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.gas_limit,
            ArbTypedTransaction::Deposit(_) => 0,
            ArbTypedTransaction::Unsigned(tx) => tx.gas,
            ArbTypedTransaction::Contract(tx) => tx.gas,
            ArbTypedTransaction::Retry(tx) => tx.gas,
            ArbTypedTransaction::SubmitRetryable(tx) => tx.gas,
            ArbTypedTransaction::Internal(_) => 0,
            ArbTypedTransaction::Eip2930(tx) => tx.gas_limit,
            ArbTypedTransaction::Eip1559(tx) => tx.gas_limit,
            ArbTypedTransaction::Eip4844(tx) => tx.gas_limit,
            ArbTypedTransaction::Eip7702(tx) => tx.gas_limit,
        }
    }

    fn gas_price(&self) -> Option<u128> {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => Some(tx.gas_price),
            ArbTypedTransaction::Eip2930(tx) => Some(tx.gas_price),
            _ => None,
        }
    }

    fn max_fee_per_gas(&self) -> u128 {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.gas_price,
            ArbTypedTransaction::Eip2930(tx) => tx.gas_price,
            ArbTypedTransaction::Unsigned(tx) => tx.gas_fee_cap.to::<u128>(),
            ArbTypedTransaction::Contract(tx) => tx.gas_fee_cap.to::<u128>(),
            ArbTypedTransaction::Retry(tx) => tx.gas_fee_cap.to::<u128>(),
            ArbTypedTransaction::SubmitRetryable(tx) => tx.gas_fee_cap.to::<u128>(),
            ArbTypedTransaction::Eip1559(tx) => tx.max_fee_per_gas,
            ArbTypedTransaction::Eip4844(tx) => tx.max_fee_per_gas,
            ArbTypedTransaction::Eip7702(tx) => tx.max_fee_per_gas,
            _ => 0,
        }
    }

    fn max_priority_fee_per_gas(&self) -> Option<u128> {
        match &self.transaction {
            ArbTypedTransaction::Eip1559(tx) => Some(tx.max_priority_fee_per_gas),
            ArbTypedTransaction::Eip4844(tx) => Some(tx.max_priority_fee_per_gas),
            ArbTypedTransaction::Eip7702(tx) => Some(tx.max_priority_fee_per_gas),
            // Legacy / 2930 / Arbitrum-internal types have no priority fee.
            _ => None,
        }
    }

    fn max_fee_per_blob_gas(&self) -> Option<u128> {
        match &self.transaction {
            ArbTypedTransaction::Eip4844(tx) => Some(tx.max_fee_per_blob_gas),
            _ => None,
        }
    }

    fn priority_fee_or_price(&self) -> u128 {
        match self.max_priority_fee_per_gas() {
            Some(p) => p,
            None => self.gas_price().unwrap_or(0),
        }
    }

    fn effective_gas_price(&self, base_fee: Option<u64>) -> u128 {
        let bf = base_fee.unwrap_or(0) as u128;
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.gas_price,
            ArbTypedTransaction::Eip2930(tx) => tx.gas_price,
            ArbTypedTransaction::Eip1559(tx) => core::cmp::min(
                tx.max_fee_per_gas,
                bf.saturating_add(tx.max_priority_fee_per_gas),
            ),
            ArbTypedTransaction::Eip7702(tx) => core::cmp::min(
                tx.max_fee_per_gas,
                bf.saturating_add(tx.max_priority_fee_per_gas),
            ),
            ArbTypedTransaction::Eip4844(tx) => core::cmp::min(
                tx.max_fee_per_gas,
                bf.saturating_add(tx.max_priority_fee_per_gas),
            ),
            // Arbitrum-internal types: gas price is determined elsewhere.
            _ => bf,
        }
    }

    fn effective_tip_per_gas(&self, base_fee: u64) -> Option<u128> {
        let bf = base_fee as u128;
        match &self.transaction {
            ArbTypedTransaction::Eip1559(tx) => Some(core::cmp::min(
                tx.max_priority_fee_per_gas,
                tx.max_fee_per_gas.saturating_sub(bf),
            )),
            ArbTypedTransaction::Eip7702(tx) => Some(core::cmp::min(
                tx.max_priority_fee_per_gas,
                tx.max_fee_per_gas.saturating_sub(bf),
            )),
            ArbTypedTransaction::Eip4844(tx) => Some(core::cmp::min(
                tx.max_priority_fee_per_gas,
                tx.max_fee_per_gas.saturating_sub(bf),
            )),
            _ => None,
        }
    }

    fn is_dynamic_fee(&self) -> bool {
        !matches!(
            self.transaction,
            ArbTypedTransaction::Legacy(_) | ArbTypedTransaction::Eip2930(_)
        )
    }

    fn kind(&self) -> TxKind {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.to,
            ArbTypedTransaction::Deposit(tx) => TxKind::Call(tx.to),
            ArbTypedTransaction::Unsigned(tx) => match tx.to {
                Some(to) => TxKind::Call(to),
                None => TxKind::Create,
            },
            ArbTypedTransaction::Contract(tx) => match tx.to {
                Some(to) => TxKind::Call(to),
                None => TxKind::Create,
            },
            ArbTypedTransaction::Retry(tx) => match tx.to {
                Some(to) => TxKind::Call(to),
                None => TxKind::Create,
            },
            ArbTypedTransaction::SubmitRetryable(_) => TxKind::Call(RETRYABLE_ADDRESS),
            ArbTypedTransaction::Internal(_) => TxKind::Call(ARBOS_ADDRESS),
            ArbTypedTransaction::Eip2930(tx) => tx.to,
            ArbTypedTransaction::Eip1559(tx) => tx.to,
            ArbTypedTransaction::Eip4844(tx) => TxKind::Call(tx.to),
            ArbTypedTransaction::Eip7702(tx) => TxKind::Call(tx.to),
        }
    }

    fn is_create(&self) -> bool {
        matches!(self.kind(), TxKind::Create)
    }

    fn value(&self) -> U256 {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => tx.value,
            ArbTypedTransaction::Deposit(tx) => tx.value,
            ArbTypedTransaction::Unsigned(tx) => tx.value,
            ArbTypedTransaction::Contract(tx) => tx.value,
            ArbTypedTransaction::Retry(tx) => tx.value,
            ArbTypedTransaction::SubmitRetryable(tx) => tx.retry_value,
            ArbTypedTransaction::Internal(_) => U256::ZERO,
            ArbTypedTransaction::Eip2930(tx) => tx.value,
            ArbTypedTransaction::Eip1559(tx) => tx.value,
            ArbTypedTransaction::Eip4844(tx) => tx.value,
            ArbTypedTransaction::Eip7702(tx) => tx.value,
        }
    }

    fn input(&self) -> &Bytes {
        match &self.transaction {
            ArbTypedTransaction::Legacy(tx) => &tx.input,
            ArbTypedTransaction::Deposit(_) => self.input_cache.get_or_init(Bytes::new),
            ArbTypedTransaction::Unsigned(tx) => self.input_cache.get_or_init(|| tx.data.clone()),
            ArbTypedTransaction::Contract(tx) => self.input_cache.get_or_init(|| tx.data.clone()),
            ArbTypedTransaction::Retry(tx) => self.input_cache.get_or_init(|| tx.data.clone()),
            ArbTypedTransaction::SubmitRetryable(tx) => self.input_cache.get_or_init(|| {
                let mut out = Vec::with_capacity(4 + tx.retry_data.len());
                out.extend_from_slice(&keccak256(SUBMIT_RETRYABLE_SIGNATURE)[..4]);
                out.extend_from_slice(&tx.retry_data);
                Bytes::from(out)
            }),
            ArbTypedTransaction::Internal(tx) => self.input_cache.get_or_init(|| tx.data.clone()),
            ArbTypedTransaction::Eip2930(tx) => &tx.input,
            ArbTypedTransaction::Eip1559(tx) => &tx.input,
            ArbTypedTransaction::Eip4844(tx) => &tx.input,
            ArbTypedTransaction::Eip7702(tx) => &tx.input,
        }
    }

    fn access_list(&self) -> Option<&alloy_eips::eip2930::AccessList> {
        match &self.transaction {
            ArbTypedTransaction::Eip2930(tx) => Some(&tx.access_list),
            ArbTypedTransaction::Eip1559(tx) => Some(&tx.access_list),
            ArbTypedTransaction::Eip4844(tx) => Some(&tx.access_list),
            ArbTypedTransaction::Eip7702(tx) => Some(&tx.access_list),
            _ => None,
        }
    }

    fn blob_versioned_hashes(&self) -> Option<&[B256]> {
        None
    }

    fn authorization_list(&self) -> Option<&[alloy_eips::eip7702::SignedAuthorization]> {
        match &self.transaction {
            ArbTypedTransaction::Eip7702(tx) => Some(&tx.authorization_list),
            _ => None,
        }
    }
}

// ---------------------------------------------------------------------------
// serde — serialize via 2718 encoding
// ---------------------------------------------------------------------------

impl serde::Serialize for ArbTransactionSigned {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: serde::Serializer,
    {
        use serde::ser::SerializeStruct;
        let mut state = serializer.serialize_struct("ArbTransactionSigned", 2)?;
        state.serialize_field("signature", &self.signature)?;
        state.serialize_field("hash", self.tx_hash())?;
        state.end()
    }
}

impl<'de> serde::Deserialize<'de> for ArbTransactionSigned {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        #[derive(serde::Deserialize)]
        struct Helper {
            signature: Signature,
            #[serde(default)]
            transaction_encoded_2718: Option<alloy_primitives::Bytes>,
        }
        let helper = Helper::deserialize(deserializer)?;
        if let Some(encoded) = helper.transaction_encoded_2718 {
            let mut slice: &[u8] = encoded.as_ref();
            let parsed = Self::network_decode(&mut slice).map_err(serde::de::Error::custom)?;
            Ok(parsed)
        } else {
            // Fallback: return a default-like empty tx (legacy with zero fields).
            Ok(Self::new_unhashed(
                ArbTypedTransaction::Legacy(TxLegacy::default()),
                helper.signature,
            ))
        }
    }
}

// ---------------------------------------------------------------------------
// Compact — required by MaybeCompact when reth-codec feature is active
// ---------------------------------------------------------------------------

#[cfg(not(target_family = "wasm"))]
impl reth_codecs::Compact for ArbTransactionSigned {
    fn to_compact<B>(&self, buf: &mut B) -> usize
    where
        B: bytes::BufMut + AsMut<[u8]>,
    {
        // Simple approach: encode via 2718 and prefix with length.
        let encoded = self.encoded_2718();
        let len = encoded.len() as u32;
        buf.put_u32(len);
        buf.put_slice(&encoded);
        // Signature
        let sig_bytes = self.signature.as_bytes();
        buf.put_slice(&sig_bytes);
        0
    }

    fn from_compact(buf: &[u8], _len: usize) -> (Self, &[u8]) {
        use bytes::Buf;
        let mut slice = buf;
        let tx_len = slice.get_u32() as usize;
        let tx_bytes = &slice[..tx_len];
        slice = &slice[tx_len..];

        let mut tx_buf = tx_bytes;
        let tx = Self::network_decode(&mut tx_buf).unwrap_or_else(|_| {
            Self::new_unhashed(
                ArbTypedTransaction::Legacy(TxLegacy::default()),
                Signature::new(U256::ZERO, U256::ZERO, false),
            )
        });

        // Read signature (65 bytes)
        if slice.len() >= 65 {
            let _sig_bytes = &slice[..65];
            slice = &slice[65..];
        }

        (tx, slice)
    }
}

// ---------------------------------------------------------------------------
// Compress / Decompress — delegates to Compact for database storage
// ---------------------------------------------------------------------------

#[cfg(not(target_family = "wasm"))]
impl reth_db_api::table::Compress for ArbTransactionSigned {
    type Compressed = Vec<u8>;

    fn compress_to_buf<B: bytes::BufMut + AsMut<[u8]>>(&self, buf: &mut B) {
        let _ = reth_codecs::Compact::to_compact(self, buf);
    }
}

#[cfg(not(target_family = "wasm"))]
impl reth_db_api::table::Decompress for ArbTransactionSigned {
    fn decompress(value: &[u8]) -> Result<Self, reth_codecs::DecompressError> {
        let (obj, _) = reth_codecs::Compact::from_compact(value, value.len());
        Ok(obj)
    }
}

// ---------------------------------------------------------------------------
// Arbitrum transaction data extraction
// ---------------------------------------------------------------------------

/// Data extracted from a SubmitRetryable transaction for processing.
#[derive(Debug, Clone)]
pub struct SubmitRetryableInfo {
    pub from: Address,
    pub deposit_value: U256,
    pub retry_value: U256,
    pub gas_fee_cap: U256,
    pub gas: u64,
    pub retry_to: Option<Address>,
    pub retry_data: Vec<u8>,
    pub beneficiary: Address,
    pub max_submission_fee: U256,
    pub fee_refund_addr: Address,
    pub l1_base_fee: U256,
    pub request_id: B256,
}

/// Data extracted from a RetryTx transaction for processing.
#[derive(Debug, Clone)]
pub struct RetryTxInfo {
    pub from: Address,
    pub ticket_id: B256,
    pub refund_to: Address,
    pub gas_fee_cap: U256,
    pub max_refund: U256,
    pub submission_fee_refund: U256,
}

/// Trait for extracting Arbitrum-specific transaction data beyond the
/// standard `Transaction` trait.
pub trait ArbTransactionExt {
    fn submit_retryable_info(&self) -> Option<SubmitRetryableInfo> {
        None
    }
    fn retry_tx_info(&self) -> Option<RetryTxInfo> {
        None
    }
    /// Compute or return cached poster calldata units for the given brotli level.
    /// Default impl calls `compute` every time; `ArbTransactionSigned` caches the result.
    fn poster_units_for(&self, _level: u64, compute: &mut dyn FnMut() -> u64) -> u64 {
        compute()
    }
}

impl ArbTransactionExt for ArbTransactionSigned {
    fn poster_units_for(&self, level: u64, compute: &mut dyn FnMut() -> u64) -> u64 {
        if let Some(&entry) = self.poster_units_cache.get() {
            let (cached_level, cached_units) = unpack_poster_units(entry);
            if cached_level == level {
                return cached_units;
            }
            return compute();
        }
        let units = compute();
        let _ = self.poster_units_cache.set(pack_poster_units(level, units));
        units
    }

    fn submit_retryable_info(&self) -> Option<SubmitRetryableInfo> {
        match &self.transaction {
            ArbTypedTransaction::SubmitRetryable(tx) => Some(SubmitRetryableInfo {
                from: tx.from,
                deposit_value: tx.deposit_value,
                retry_value: tx.retry_value,
                gas_fee_cap: tx.gas_fee_cap,
                gas: tx.gas,
                retry_to: tx.retry_to,
                retry_data: tx.retry_data.to_vec(),
                beneficiary: tx.beneficiary,
                max_submission_fee: tx.max_submission_fee,
                fee_refund_addr: tx.fee_refund_addr,
                l1_base_fee: tx.l1_base_fee,
                request_id: tx.request_id,
            }),
            _ => None,
        }
    }

    fn retry_tx_info(&self) -> Option<RetryTxInfo> {
        match &self.transaction {
            ArbTypedTransaction::Retry(tx) => Some(RetryTxInfo {
                from: tx.from,
                ticket_id: tx.ticket_id,
                refund_to: tx.refund_to,
                gas_fee_cap: tx.gas_fee_cap,
                max_refund: tx.max_refund,
                submission_fee_refund: tx.submission_fee_refund,
            }),
            _ => None,
        }
    }
}

/// Standard Ethereum transaction envelopes don't carry retryable data.
impl<T> ArbTransactionExt for alloy_consensus::EthereumTxEnvelope<T> {}

#[cfg(test)]
mod tests {
    use alloy_primitives::hex;

    use super::*;

    #[test]
    fn arbitrum_transactions_match_nitro_encoding() {
        let nitro_encodings = [
            "65f84082a4b194000000000000000000000000000000000000000107843b9aca0082520894000000000000000000000000000000000000000284075bcd1584deadbeef",
            "66f85a82a4b1a00102030405060708090a0b0c0d0e0f000102030405060708090a0b0c0d0e0f00940000000000000000000000000000000000000001847735940082c3509400000000000000000000000000000000000000020582cafe",
            "68f87882a4b10194000000000000000000000000000000000000000184b2d05e00830124f89400000000000000000000000000000000000000020983aabbcca01112131415161718191a1b1c1d1e1f001112131415161718191a1b1c1d1e1f009400000000000000000000000000000000000000038203e88201f4",
            "69f88c82a4b1a00102030405060708090a0b0c0d0e0f000102030405060708090a0b0c0d0e0f00940000000000000000000000000000000000000001648207d084ee6b28008301d4c09400000000000000000000000000000000000000022a940000000000000000000000000000000000000003820309940000000000000000000000000000000000000004820102",
            "6ac582a4b18199",
            "64f84f82a4b1a00102030405060708090a0b0c0d0e0f000102030405060708090a0b0c0d0e0f0094000000000000000000000000000000000000000194000000000000000000000000000000000000000280",
        ];
        for encoding in nitro_encodings {
            let bytes = hex::decode(encoding).expect("hex");
            let decoded =
                ArbTransactionSigned::decode_2718_exact(bytes.as_slice()).expect("decode");
            let rebuilt = ArbTransactionSigned::new_unhashed(
                decoded.transaction,
                ArbTransactionSigned::zero_sig(),
            );
            assert_eq!(rebuilt.encoded_2718(), bytes, "{encoding}");
            assert_eq!(rebuilt.encode_2718_len(), bytes.len(), "{encoding}");
        }
    }

    #[test]
    fn roundtrip_unsigned_tx() {
        let tx = ArbUnsignedTx {
            chain_id: U256::from(42161u64),
            from: alloy_primitives::address!("00000000000000000000000000000000000000aa"),
            nonce: 7,
            gas_fee_cap: U256::from(1_000_000u64),
            gas: 21000,
            to: Some(alloy_primitives::address!(
                "00000000000000000000000000000000000000bb"
            )),
            value: U256::from(123u64),
            data: Vec::new().into(),
        };

        let mut enc = Vec::with_capacity(1 + tx.length());
        enc.push(ArbTxType::ArbitrumUnsignedTx.as_u8());
        tx.encode(&mut enc);

        let signed =
            ArbTransactionSigned::decode_2718_exact(enc.as_slice()).expect("typed decode ok");
        assert_eq!(signed.tx_type(), ArbTxTypeLocal::Unsigned);
        assert_eq!(signed.chain_id(), Some(42161));
        assert_eq!(signed.nonce(), 7);
        assert_eq!(signed.gas_limit(), 21000);
        assert_eq!(signed.value(), U256::from(123u64));
    }

    #[test]
    fn deposit_tx_has_zero_gas() {
        let tx = ArbDepositTx {
            chain_id: U256::from(42161u64),
            l1_request_id: B256::ZERO,
            from: Address::ZERO,
            to: Address::ZERO,
            value: U256::from(100u64),
        };

        let signed = ArbTransactionSigned::new_unhashed(
            ArbTypedTransaction::Deposit(tx),
            ArbTransactionSigned::zero_sig(),
        );

        assert_eq!(signed.gas_limit(), 0);
        assert_eq!(signed.nonce(), 0);
        assert_eq!(signed.tx_type(), ArbTxTypeLocal::Deposit);
    }

    #[test]
    fn size_counts_calldata() {
        let signed = |data: Vec<u8>| {
            ArbTransactionSigned::new_unhashed(
                ArbTypedTransaction::Internal(ArbInternalTx {
                    chain_id: U256::from(42161u64),
                    data: data.into(),
                }),
                ArbTransactionSigned::zero_sig(),
            )
        };

        assert_eq!(
            signed(vec![0; 1000]).size() - signed(Vec::new()).size(),
            1000
        );
    }
}
