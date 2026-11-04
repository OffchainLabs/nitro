// Copyright 2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::sync::{Arc, Mutex};

use arbutil::evm::api::Gas;

/// A rendezvous between replay's coroutine and a stylus cothread: the protocol is strict
/// request/response, so each direction holds at most one message in flight.
#[derive(Default)]
pub struct MessageQueue {
    to_cothread: Option<MessageToCothread>,
    from_cothread: Option<MessageFromCothread>,
}

impl MessageQueue {
    pub fn new() -> Arc<Mutex<Self>> {
        Arc::new(Mutex::new(Self::default()))
    }

    pub fn send_from_cothread(&mut self, msg: MessageFromCothread) {
        let previous = self.from_cothread.replace(msg);
        assert!(previous.is_none(), "cothread message still in flight");
    }

    pub fn peek_from_cothread(&self) -> Option<MessageFromCothread> {
        self.from_cothread.clone()
    }

    pub fn mark_read_from_cothread(&mut self) {
        self.from_cothread = None;
    }

    pub fn send_to_cothread(&mut self, msg: MessageToCothread) {
        let previous = self.to_cothread.replace(msg);
        assert!(previous.is_none(), "replay message still in flight");
    }

    pub fn read_to_cothread(&mut self) -> Option<MessageToCothread> {
        self.to_cothread.take()
    }
}

#[derive(Clone)]
pub struct MessageToCothread {
    pub result: Vec<u8>,
    pub raw_data: Vec<u8>,
    pub cost: Gas,
}

#[derive(Clone)]
pub struct MessageFromCothread {
    pub req_type: u32,
    pub req_data: Vec<u8>,
}

#[cfg(test)]
mod tests {
    use super::*;

    fn to_msg(tag: u8) -> MessageToCothread {
        MessageToCothread {
            result: vec![tag],
            raw_data: vec![tag, tag],
            cost: Gas(tag as u64),
        }
    }

    #[test]
    fn read_consumes_the_message() {
        let mut q = MessageQueue::default();
        q.send_to_cothread(to_msg(1));
        assert_eq!(q.read_to_cothread().unwrap().result, vec![1]);
        assert!(q.read_to_cothread().is_none());
    }

    #[test]
    #[should_panic(expected = "replay message still in flight")]
    fn double_send_to_cothread_panics() {
        let mut q = MessageQueue::default();
        q.send_to_cothread(to_msg(1));
        q.send_to_cothread(to_msg(2));
    }

    #[test]
    fn peek_does_not_consume_and_mark_does() {
        let mut q = MessageQueue::default();
        q.send_from_cothread(MessageFromCothread {
            req_type: 7,
            req_data: vec![9],
        });
        assert_eq!(q.peek_from_cothread().unwrap().req_type, 7);
        assert_eq!(q.peek_from_cothread().unwrap().req_type, 7);
        q.mark_read_from_cothread();
        assert!(q.peek_from_cothread().is_none());
    }

    #[test]
    #[should_panic(expected = "cothread message still in flight")]
    fn double_send_from_cothread_panics() {
        let mut q = MessageQueue::default();
        q.send_from_cothread(MessageFromCothread {
            req_type: 1,
            req_data: vec![],
        });
        q.send_from_cothread(MessageFromCothread {
            req_type: 2,
            req_data: vec![],
        });
    }
}
