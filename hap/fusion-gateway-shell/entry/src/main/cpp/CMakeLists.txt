cmake_minimum_required(VERSION 3.5.0)
project(gateway_spawn)

set(NATIVERENDER_ROOT_PATH ${CMAKE_CURRENT_SOURCE_DIR})

add_library(gateway_spawn SHARED gateway_spawn.cpp)
target_link_libraries(gateway_spawn PUBLIC libace_napi.z.so)
