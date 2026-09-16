// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

//! Read-only access to go-ethereum freezer tables.

mod error;

use std::{
    fs::File,
    io::{Read, Seek, SeekFrom},
    path::{Path, PathBuf},
};

use alloy_consensus::Header;
use alloy_primitives::B256;
use alloy_rlp::Decodable;
pub use error::FreezerError;
use reth_primitives_traits::SealedHeader;

const INDEX_ENTRY_SIZE: u64 = 6;

pub struct Freezer {
    headers: FreezerTable,
    hashes: FreezerTable,
}

impl Freezer {
    /// Opens the freezer tables in an `ancient` directory.
    pub fn open(dir: impl AsRef<Path>) -> Result<Self, FreezerError> {
        let dir = dir.as_ref();
        Ok(Self {
            headers: FreezerTable::open(dir, "headers", true)?,
            hashes: FreezerTable::open(dir, "hashes", false)?,
        })
    }

    /// Reads canonical block `number` sealed with the hash stored by geth.
    pub fn header(&mut self, number: u64) -> Result<SealedHeader<Header>, FreezerError> {
        let raw_header = self.headers.get(number)?;
        let header = Header::decode(&mut raw_header.as_slice())
            .map_err(|source| FreezerError::HeaderDecode { number, source })?;
        if header.number != number {
            return Err(FreezerError::HeaderNumber {
                number,
                header_number: header.number,
            });
        }
        let raw_hash = self.hashes.get(number)?;
        let hash = B256::try_from(raw_hash.as_slice()).map_err(|_| FreezerError::HashLength {
            number,
            len: raw_hash.len(),
        })?;
        Ok(SealedHeader::new(header, hash))
    }
}

#[derive(Clone, Copy)]
struct IndexEntry {
    file: u32,
    offset: u32,
}

struct FreezerTable {
    dir: PathBuf,
    index_path: PathBuf,
    name: &'static str,
    compressed: bool,
    index: File,
    len: u64,
    tail: u64,
}

impl FreezerTable {
    fn open(dir: &Path, name: &'static str, compressed: bool) -> Result<Self, FreezerError> {
        let index_path = dir.join(format!(
            "{name}.{}",
            if compressed { "cidx" } else { "ridx" }
        ));
        let index = File::open(&index_path).map_err(|source| FreezerError::Io {
            action: "open freezer index",
            path: index_path.clone(),
            source,
        })?;
        let size = index
            .metadata()
            .map_err(|source| FreezerError::Io {
                action: "read freezer index metadata",
                path: index_path.clone(),
                source,
            })?
            .len();
        if size < INDEX_ENTRY_SIZE || size % INDEX_ENTRY_SIZE != 0 {
            return Err(FreezerError::InvalidIndexSize {
                path: index_path,
                size,
            });
        }
        let mut table = Self {
            dir: dir.to_path_buf(),
            index_path,
            name,
            compressed,
            index,
            len: size / INDEX_ENTRY_SIZE - 1,
            tail: 0,
        };
        table.tail = table.read_entry(0)?.offset as u64;
        Ok(table)
    }

    fn get(&mut self, number: u64) -> Result<Vec<u8>, FreezerError> {
        if number < self.tail || number - self.tail >= self.len {
            return Err(FreezerError::MissingItem {
                table: self.name,
                number,
                tail: self.tail,
                len: self.len,
            });
        }
        let position = number - self.tail;
        let mut start = self.read_entry(position)?;
        let end = self.read_entry(position + 1)?;
        if position == 0 {
            start = IndexEntry {
                file: end.file,
                offset: 0,
            };
        }
        let from = if start.file == end.file {
            start.offset
        } else {
            0
        };
        if end.offset < from {
            return Err(FreezerError::CorruptIndex {
                table: self.name,
                number,
            });
        }
        let data_path = self.dir.join(format!(
            "{}.{:04}.{}",
            self.name,
            end.file,
            if self.compressed { "cdat" } else { "rdat" }
        ));
        let mut data = File::open(&data_path).map_err(|source| FreezerError::Io {
            action: "open freezer data file",
            path: data_path.clone(),
            source,
        })?;
        data.seek(SeekFrom::Start(from as u64))
            .map_err(|source| FreezerError::Io {
                action: "seek freezer data file",
                path: data_path.clone(),
                source,
            })?;
        let mut raw = vec![0u8; (end.offset - from) as usize];
        data.read_exact(&mut raw)
            .map_err(|source| FreezerError::Io {
                action: "read freezer data file",
                path: data_path,
                source,
            })?;
        if !self.compressed {
            return Ok(raw);
        }
        snap::raw::Decoder::new()
            .decompress_vec(&raw)
            .map_err(|source| FreezerError::Decompression {
                table: self.name,
                number,
                source,
            })
    }

    fn read_entry(&mut self, position: u64) -> Result<IndexEntry, FreezerError> {
        let mut buf = [0u8; INDEX_ENTRY_SIZE as usize];
        self.index
            .seek(SeekFrom::Start(position * INDEX_ENTRY_SIZE))
            .map_err(|source| FreezerError::Io {
                action: "seek freezer index",
                path: self.index_path.clone(),
                source,
            })?;
        self.index
            .read_exact(&mut buf)
            .map_err(|source| FreezerError::Io {
                action: "read freezer index",
                path: self.index_path.clone(),
                source,
            })?;
        Ok(IndexEntry {
            file: u16::from_be_bytes([buf[0], buf[1]]) as u32,
            offset: u32::from_be_bytes([buf[2], buf[3], buf[4], buf[5]]),
        })
    }
}

#[cfg(test)]
mod tests {
    use alloy_rlp::Encodable;

    use super::*;

    fn write_table(dir: &Path, name: &str, compressed: bool, items: &[Vec<u8>], split_at: usize) {
        let (idx, dat) = if compressed {
            ("cidx", "cdat")
        } else {
            ("ridx", "rdat")
        };
        let mut index = Vec::new();
        let mut files: Vec<Vec<u8>> = vec![Vec::new()];
        index.extend_from_slice(&0u16.to_be_bytes());
        index.extend_from_slice(&0u32.to_be_bytes());
        for (i, item) in items.iter().enumerate() {
            if i == split_at {
                files.push(Vec::new());
            }
            let file = files.len() - 1;
            let encoded = if compressed {
                snap::raw::Encoder::new().compress_vec(item).unwrap()
            } else {
                item.clone()
            };
            files[file].extend_from_slice(&encoded);
            index.extend_from_slice(&(file as u16).to_be_bytes());
            index.extend_from_slice(&(files[file].len() as u32).to_be_bytes());
        }
        std::fs::write(dir.join(format!("{name}.{idx}")), index).unwrap();
        for (file, data) in files.iter().enumerate() {
            std::fs::write(dir.join(format!("{name}.{file:04}.{dat}")), data).unwrap();
        }
    }

    fn header(number: u64) -> Header {
        Header {
            number,
            timestamp: 1_000 + number,
            gas_limit: 0xbd36dae,
            ..Default::default()
        }
    }

    #[test]
    fn reads_headers_and_hashes_across_data_files() {
        let dir = tempfile::tempdir().unwrap();
        let ancient = dir.path().join("ancient");
        std::fs::create_dir(&ancient).unwrap();
        let headers: Vec<Vec<u8>> = (0..5)
            .map(|n| {
                let mut buf = Vec::new();
                header(n).encode(&mut buf);
                buf
            })
            .collect();
        let hashes: Vec<Vec<u8>> = (0..5)
            .map(|n| B256::repeat_byte(n as u8).to_vec())
            .collect();
        write_table(&ancient, "headers", true, &headers, 3);
        write_table(&ancient, "hashes", false, &hashes, 2);

        let mut freezer = Freezer::open(&ancient).expect("open freezer");
        for number in [0, 2, 3, 4] {
            let sealed = freezer.header(number).expect("read header");
            assert_eq!(sealed.number, number);
            assert_eq!(sealed.timestamp, 1_000 + number);
            assert_eq!(sealed.hash(), B256::repeat_byte(number as u8));
        }
        assert!(matches!(
            freezer.header(5),
            Err(FreezerError::MissingItem { number: 5, .. })
        ));
    }

    #[test]
    fn rejects_directories_without_a_freezer() {
        let dir = tempfile::tempdir().unwrap();
        assert!(matches!(
            Freezer::open(dir.path()),
            Err(FreezerError::Io { .. })
        ));
    }

    #[test]
    fn rejects_invalid_index_size() {
        let dir = tempfile::tempdir().unwrap();
        std::fs::write(dir.path().join("headers.cidx"), [0]).unwrap();
        assert!(matches!(
            Freezer::open(dir.path()),
            Err(FreezerError::InvalidIndexSize { size: 1, .. })
        ));
    }

    #[test]
    #[ignore = "requires an extracted Arbitrum One Classic export"]
    fn reads_arbitrum_one_classic_tip() {
        let chain_data = std::env::var_os("CLASSIC_CHAIN_DATA")
            .map(PathBuf::from)
            .expect("set CLASSIC_CHAIN_DATA to the export's nitro/l2chaindata directory");
        let tip = Freezer::open(chain_data.join("ancient"))
            .expect("open freezer")
            .header(22_207_816)
            .expect("read Classic tip");
        assert_eq!(
            tip.hash(),
            "0xa903d86321a537beab1a892c387c3198a6dd75dbd4a68346b04642770d20d8fe"
                .parse::<B256>()
                .unwrap()
        );
        assert_eq!(tip.timestamp, 0x630f70f6);
        assert_eq!(tip.gas_limit, 0xbd36dae);
    }
}
