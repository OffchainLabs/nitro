// Copyright 2021-2026, Offchain Labs, Inc.
// For license information, see https://github.com/OffchainLabs/nitro/blob/master/LICENSE.md

use std::io::Write;

use crate::scenarios::data_type::DataType;

fn write_line(wat: &mut Vec<u8>, line: &str) {
    writeln!(wat, "{line}").expect("writing to a Vec cannot fail");
}

pub fn write_specific_wat_beginning(
    wat: &mut Vec<u8>,
    data_type: DataType,
    number_of_arguments: usize,
) {
    let parameters = vec![format!(" {data_type}"); number_of_arguments].concat();
    write_line(
        wat,
        &format!("        (type $with_arguments_type (func (param{parameters})))"),
    );
    write_line(
        wat,
        "        (func $with_arguments (type $with_arguments_type) nop)",
    );
    write_line(wat, "        (table 1 funcref)");
    write_line(wat, "        (elem (i32.const 0) $with_arguments)");
}

fn write_arguments(wat: &mut Vec<u8>, data_type: &DataType, number_of_arguments: usize) {
    for _ in 0..number_of_arguments {
        write_line(wat, &format!("            {data_type}.const 1"));
    }
}

pub fn write_wat_ops(
    wat: &mut Vec<u8>,
    number_of_ops_per_loop_iteration: usize,
    data_type: DataType,
    number_of_arguments: usize,
) {
    for _ in 0..number_of_ops_per_loop_iteration {
        write_arguments(wat, &data_type, number_of_arguments);
        write_line(wat, "            call $with_arguments");
    }
}

pub fn write_indirect_wat_ops(
    wat: &mut Vec<u8>,
    number_of_ops_per_loop_iteration: usize,
    data_type: DataType,
    number_of_arguments: usize,
) {
    for _ in 0..number_of_ops_per_loop_iteration {
        write_arguments(wat, &data_type, number_of_arguments);
        write_line(wat, "            i32.const 0");
        write_line(wat, "            call_indirect (type $with_arguments_type)");
    }
}
