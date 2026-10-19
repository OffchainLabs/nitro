// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md
use std::collections::HashMap;

use super::DaReader;

/// Selects the [`DaReader`] for a batch by its header byte.
///
/// The header byte is the first byte of a sequencer message's payload and
/// identifies which DA provider produced the batch.
#[derive(Default)]
pub struct DaReaderRegistry {
    readers: HashMap<u8, Box<dyn DaReader>>,
}

impl DaReaderRegistry {
    /// Construct an empty registry.
    pub fn new() -> Self {
        Self::default()
    }

    /// Register a reader with the given header byte.
    pub fn register(
        &mut self,
        header_byte: u8,
        reader: impl DaReader + 'static,
    ) -> Result<(), DuplicateHeaderByte> {
        use std::collections::hash_map::Entry;

        match self.readers.entry(header_byte) {
            Entry::Occupied(_) => Err(DuplicateHeaderByte(header_byte)),
            Entry::Vacant(vacant) => {
                vacant.insert(Box::new(reader));
                Ok(())
            }
        }
    }

    /// Returns the reader registered for `header_byte`, or `None` if none registered.
    pub fn get_reader(&self, header_byte: u8) -> Option<&dyn DaReader> {
        self.readers.get(&header_byte).map(|reader| &**reader)
    }
}

/// A reader with the given header byte has already been registered.
#[derive(Debug, thiserror::Error)]
#[error("header byte already in registry: {0:#04x}")]
pub struct DuplicateHeaderByte(u8);

#[cfg(test)]
mod tests {
    use alloy_primitives::B256;

    use super::*;
    use crate::da::MockDaReader;

    /// The batch coordinates every registered reader is keyed on.
    const BATCH_NUM: u64 = 1;
    const SEQ_MSG: &[u8] = &[0xaa];

    fn block_hash() -> B256 {
        B256::repeat_byte(0x11)
    }

    /// A reader that reads `payload` back for the shared batch coordinates above.
    fn mock_reader(payload: Vec<u8>) -> MockDaReader {
        let mut mock = MockDaReader::new();
        mock.with_batch(BATCH_NUM, block_hash(), SEQ_MSG, payload);
        mock
    }

    /// Reads the payload back through a reader handed out by the registry.
    fn read(reader: &dyn DaReader) -> Vec<u8> {
        reader
            .recover_payload(BATCH_NUM, block_hash(), SEQ_MSG)
            .unwrap()
    }

    #[test]
    fn get_reader_routes_to_registered_reader() {
        let mut registry = DaReaderRegistry::new();
        registry.register(0x80, mock_reader(vec![1, 2, 3])).unwrap();

        let reader = registry.get_reader(0x80).expect("reader was registered");
        assert_eq!(read(reader), vec![1, 2, 3]);
    }

    #[test]
    fn get_reader_unregistered_byte_is_none() {
        let registry = DaReaderRegistry::new();
        assert!(registry.get_reader(0x80).is_none());
    }

    #[test]
    fn get_reader_matches_exact_byte_only() {
        let mut registry = DaReaderRegistry::new();
        registry.register(0x80, mock_reader(vec![0xaa])).unwrap();

        // A registered reader does not answer for any other header byte.
        assert!(registry.get_reader(0x50).is_none());
    }

    #[test]
    fn distinct_header_bytes_route_to_distinct_readers() {
        let mut registry = DaReaderRegistry::new();
        registry.register(0x80, mock_reader(vec![0xaa])).unwrap();
        registry.register(0x50, mock_reader(vec![0xbb])).unwrap();

        assert_eq!(read(registry.get_reader(0x80).unwrap()), vec![0xaa]);
        assert_eq!(read(registry.get_reader(0x50).unwrap()), vec![0xbb]);
    }

    #[test]
    fn duplicate_registration_errors_and_keeps_original() {
        let mut registry = DaReaderRegistry::new();
        registry.register(0x80, mock_reader(vec![0xaa])).unwrap();

        let err = registry
            .register(0x80, mock_reader(vec![0xbb]))
            .unwrap_err();
        assert_eq!(err.0, 0x80);
        assert_eq!(err.to_string(), "header byte already in registry: 0x80");

        // The failed registration must not overwrite the existing reader.
        assert_eq!(read(registry.get_reader(0x80).unwrap()), vec![0xaa]);
    }
}
