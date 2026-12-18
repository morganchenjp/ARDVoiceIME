cmake_minimum_required(VERSION 3.16)
project(arvoice-addon LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_POSITION_INDEPENDENT_CODE ON)

find_package(PkgConfig REQUIRED)
pkg_check_modules(FCITX5 REQUIRED IMPORTED_TARGET Fcitx5Core)

add_library(arvoice SHARED src/arvoice.cpp)
target_link_libraries(arvoice PRIVATE PkgConfig::FCITX5)
target_compile_options(arvoice PRIVATE -Wall -Wextra)
set_target_properties(arvoice PROPERTIES
    PREFIX "lib"
    OUTPUT_NAME "arvoice"
)
