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

fn io_error(action: &'static str, path: &Path) -> impl FnOnce(std::io::Error) -> FreezerError {
    let path = path.to_path_buf();
    move |source| FreezerError::Io {
        action,
        path,
        source,
    }
}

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
        let sealed = SealedHeader::seal_slow(header);
        if sealed.hash() != hash {
            return Err(FreezerError::HeaderHashMismatch {
                number,
                expected: hash,
                got: sealed.hash(),
            });
        }
        Ok(sealed)
    }
}

#[derive(Clone, Copy)]
struct IndexEntry {
    file: u16,
    offset: u32,
}

struct FreezerTable {
    dir: PathBuf,
    index_path: PathBuf,
    name: &'static str,
    compressed: bool,
    index: File,
    item_count: u64,
    tail: u64,
}

impl FreezerTable {
    fn open(dir: &Path, name: &'static str, compressed: bool) -> Result<Self, FreezerError> {
        let index_path = dir.join(format!(
            "{name}.{}",
            if compressed { "cidx" } else { "ridx" }
        ));
        let index = File::open(&index_path).map_err(io_error("open freezer index", &index_path))?;
        let size = index
            .metadata()
            .map_err(io_error("read freezer index metadata", &index_path))?
            .len();
        if size < INDEX_ENTRY_SIZE || size % INDEX_ENTRY_SIZE != 0 {
            return Err(FreezerError::InvalidIndexSize {
                path: index_path,
                size,
            });
        }
        let index_entry_count = size / INDEX_ENTRY_SIZE;
        let mut table = Self {
            dir: dir.to_path_buf(),
            index_path,
            name,
            compressed,
            index,
            item_count: index_entry_count - 1,
            tail: 0,
        };
        table.tail = table.read_entry(0)?.offset as u64;
        Ok(table)
    }

    fn get(&mut self, number: u64) -> Result<Vec<u8>, FreezerError> {
        if number < self.tail || number - self.tail >= self.item_count {
            return Err(FreezerError::MissingItem {
                table: self.name,
                number,
                tail: self.tail,
                item_count: self.item_count,
            });
        }
        let position = number - self.tail;
        let mut start = self.read_entry(position)?;
        let end = self.read_entry(position + 1)?;
        let valid = if position == 0 {
            end.file == start.file || start.file.checked_add(1) == Some(end.file)
        } else if end.file == start.file {
            end.offset >= start.offset
        } else {
            start.file.checked_add(1) == Some(end.file) && end.offset != 0
        };
        if !valid {
            return Err(FreezerError::CorruptIndex {
                table: self.name,
                number,
            });
        }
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
        // Geth rolls over before writing an item, so it is always stored wholly in `end.file`.
        let data_path = self.dir.join(format!(
            "{}.{:04}.{}",
            self.name,
            end.file,
            if self.compressed { "cdat" } else { "rdat" }
        ));
        let mut data =
            File::open(&data_path).map_err(io_error("open freezer data file", &data_path))?;
        data.seek(SeekFrom::Start(from as u64))
            .map_err(io_error("seek freezer data file", &data_path))?;
        let mut raw = vec![0u8; (end.offset - from) as usize];
        data.read_exact(&mut raw)
            .map_err(io_error("read freezer data file", &data_path))?;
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
            .map_err(io_error("seek freezer index", &self.index_path))?;
        self.index
            .read_exact(&mut buf)
            .map_err(io_error("read freezer index", &self.index_path))?;
        Ok(IndexEntry {
            file: u16::from_be_bytes([buf[0], buf[1]]),
            offset: u32::from_be_bytes([buf[2], buf[3], buf[4], buf[5]]),
        })
    }
}

#[cfg(test)]
mod tests {
    use alloy_rlp::Encodable;
    use arb_chainspec::ARBITRUM_ONE_NITRO_GENESIS_BLOCK;

    use super::*;

    fn write_table(dir: &Path, name: &str, compressed: bool, items: &[Vec<u8>], split_at: usize) {
        write_table_with_tail(dir, name, compressed, items, split_at, 0);
    }

    fn write_table_with_tail(
        dir: &Path,
        name: &str,
        compressed: bool,
        items: &[Vec<u8>],
        split_at: usize,
        tail: u32,
    ) {
        let (idx, dat) = if compressed {
            ("cidx", "cdat")
        } else {
            ("ridx", "rdat")
        };
        let mut index = Vec::new();
        let mut files: Vec<Vec<u8>> = vec![Vec::new()];
        index.extend_from_slice(&0u16.to_be_bytes());
        index.extend_from_slice(&tail.to_be_bytes());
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

    fn overwrite_index_entry(
        dir: &Path,
        name: &str,
        compressed: bool,
        position: usize,
        file: u16,
        offset: u32,
    ) {
        let extension = if compressed { "cidx" } else { "ridx" };
        let path = dir.join(format!("{name}.{extension}"));
        let mut index = std::fs::read(&path).unwrap();
        let start = position * INDEX_ENTRY_SIZE as usize;
        index[start..start + 2].copy_from_slice(&file.to_be_bytes());
        index[start + 2..start + 6].copy_from_slice(&offset.to_be_bytes());
        std::fs::write(path, index).unwrap();
    }

    #[test]
    fn reads_headers_and_hashes_across_data_files() {
        let dir = tempfile::tempdir().unwrap();
        let ancient = dir.path().join("ancient");
        std::fs::create_dir(&ancient).unwrap();
        let headers: Vec<_> = (0..5).map(header).collect();
        let encoded_headers: Vec<Vec<u8>> = headers
            .iter()
            .map(|header| {
                let mut buf = Vec::new();
                header.encode(&mut buf);
                buf
            })
            .collect();
        let hashes: Vec<Vec<u8>> = headers
            .iter()
            .map(|header| header.hash_slow().to_vec())
            .collect();
        write_table(&ancient, "headers", true, &encoded_headers, 3);
        write_table(&ancient, "hashes", false, &hashes, 2);

        let mut freezer = Freezer::open(&ancient).expect("open freezer");
        for number in [0, 2, 3, 4] {
            let sealed = freezer.header(number).expect("read header");
            assert_eq!(sealed.number, number);
            assert_eq!(sealed.timestamp, 1_000 + number);
            assert_eq!(sealed.hash(), headers[number as usize].hash_slow());
        }
        assert!(matches!(
            freezer.header(5),
            Err(FreezerError::MissingItem { number: 5, .. })
        ));
    }

    #[test]
    fn item_count_is_relative_to_nonzero_tail() {
        let dir = tempfile::tempdir().unwrap();
        let ancient = dir.path().join("ancient");
        std::fs::create_dir(&ancient).unwrap();
        let headers: Vec<_> = (10..13).map(header).collect();
        let encoded_headers: Vec<Vec<u8>> = headers
            .iter()
            .map(|header| {
                let mut buf = Vec::new();
                header.encode(&mut buf);
                buf
            })
            .collect();
        let hashes: Vec<Vec<u8>> = headers
            .iter()
            .map(|header| header.hash_slow().to_vec())
            .collect();
        write_table_with_tail(&ancient, "headers", true, &encoded_headers, 2, 10);
        write_table_with_tail(&ancient, "hashes", false, &hashes, 1, 10);

        let mut freezer = Freezer::open(&ancient).expect("open freezer");
        for number in 10..13 {
            assert_eq!(freezer.header(number).expect("read header").number, number);
        }
        for number in [9, 13] {
            assert!(matches!(
                freezer.header(number),
                Err(FreezerError::MissingItem {
                    number: missing,
                    tail: 10,
                    item_count: 3,
                    ..
                }) if missing == number
            ));
        }
    }

    #[test]
    fn rejects_header_hash_mismatch() {
        let dir = tempfile::tempdir().unwrap();
        let ancient = dir.path().join("ancient");
        std::fs::create_dir(&ancient).unwrap();
        let header = header(0);
        let mut encoded_header = Vec::new();
        header.encode(&mut encoded_header);
        write_table(&ancient, "headers", true, &[encoded_header], 1);
        write_table(
            &ancient,
            "hashes",
            false,
            &[B256::repeat_byte(0xff).to_vec()],
            1,
        );

        let mut freezer = Freezer::open(&ancient).expect("open freezer");
        assert!(matches!(
            freezer.header(0),
            Err(FreezerError::HeaderHashMismatch {
                number: 0,
                expected,
                got,
            }) if expected == B256::repeat_byte(0xff) && got == header.hash_slow()
        ));
    }

    #[test]
    fn rejects_invalid_compressed_data() {
        let dir = tempfile::tempdir().unwrap();
        write_table(dir.path(), "headers", true, &[vec![1]], 1);
        let data_path = dir.path().join("headers.0000.cdat");
        let data_len = std::fs::metadata(&data_path).unwrap().len() as usize;
        std::fs::write(data_path, vec![0xff; data_len]).unwrap();

        let mut table = FreezerTable::open(dir.path(), "headers", true).unwrap();
        assert!(matches!(
            table.get(0),
            Err(FreezerError::Decompression {
                table: "headers",
                number: 0,
                ..
            })
        ));
    }

    #[test]
    fn rejects_invalid_header_encoding() {
        let dir = tempfile::tempdir().unwrap();
        write_table(dir.path(), "headers", true, &[vec![0xff]], 1);
        write_table(dir.path(), "hashes", false, &[B256::ZERO.to_vec()], 1);

        let mut freezer = Freezer::open(dir.path()).unwrap();
        assert!(matches!(
            freezer.header(0),
            Err(FreezerError::HeaderDecode { number: 0, .. })
        ));
    }

    #[test]
    fn rejects_wrong_header_number() {
        let dir = tempfile::tempdir().unwrap();
        let mut encoded_header = Vec::new();
        header(1).encode(&mut encoded_header);
        write_table(dir.path(), "headers", true, &[encoded_header], 1);
        write_table(dir.path(), "hashes", false, &[B256::ZERO.to_vec()], 1);

        let mut freezer = Freezer::open(dir.path()).unwrap();
        assert!(matches!(
            freezer.header(0),
            Err(FreezerError::HeaderNumber {
                number: 0,
                header_number: 1,
            })
        ));
    }

    #[test]
    fn rejects_invalid_hash_length() {
        let dir = tempfile::tempdir().unwrap();
        let mut encoded_header = Vec::new();
        header(0).encode(&mut encoded_header);
        write_table(dir.path(), "headers", true, &[encoded_header], 1);
        write_table(dir.path(), "hashes", false, &[vec![0; 31]], 1);

        let mut freezer = Freezer::open(dir.path()).unwrap();
        assert!(matches!(
            freezer.header(0),
            Err(FreezerError::HashLength { number: 0, len: 31 })
        ));
    }

    #[test]
    fn rejects_corrupt_index_transitions() {
        for (start_file, start_offset, end_file, end_offset) in
            [(0, 1, 2, 2), (1, 1, 0, 2), (0, 1, 1, 0), (0, 2, 0, 1)]
        {
            let dir = tempfile::tempdir().unwrap();
            write_table(dir.path(), "hashes", false, &[vec![1], vec![2], vec![3]], 3);
            overwrite_index_entry(dir.path(), "hashes", false, 1, start_file, start_offset);
            overwrite_index_entry(dir.path(), "hashes", false, 2, end_file, end_offset);

            let mut table = FreezerTable::open(dir.path(), "hashes", false).unwrap();
            assert!(matches!(
                table.get(1),
                Err(FreezerError::CorruptIndex {
                    table: "hashes",
                    number: 1,
                })
            ));
        }
    }

    #[test]
    fn rejects_invalid_first_index_file_transition() {
        let dir = tempfile::tempdir().unwrap();
        write_table(dir.path(), "hashes", false, &[vec![1]], 1);
        overwrite_index_entry(dir.path(), "hashes", false, 1, 2, 1);

        let mut table = FreezerTable::open(dir.path(), "hashes", false).unwrap();
        assert!(matches!(
            table.get(0),
            Err(FreezerError::CorruptIndex {
                table: "hashes",
                number: 0,
            })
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
            .header(ARBITRUM_ONE_NITRO_GENESIS_BLOCK - 1)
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
